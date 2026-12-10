package capture

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver ("sqlite")

	"github.com/gfuener/quack-back/internal/config"
)

// AgentOpenCode is the agent name used for OpenCode sessions.
const AgentOpenCode = "opencode"

// openOpenCode opens OpenCode's database read-only. quackback only ever reads
// the session tables (v1: session, message, part; v2: session_v2,
// session_message). The same database holds account, credential and
// env_secret tables, which are never queried.
func openOpenCode(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("OpenCode database not found at %s", path)
	}
	return sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(3000)&_pragma=query_only(1)")
}

// ImportOpenCode syncs OpenCode sessions updated in the last `days` days
// (or just one session when sessionID is set). Sub-agent sessions are skipped.
func ImportOpenCode(cfg *config.Config, days int, sessionID string) (int, error) {
	path := cfg.Sources.OpenCodeDB()
	db, err := openOpenCode(path)
	if err != nil {
		return 0, err
	}
	defer db.Close()

	// OpenCode 2.x moved sessions to session_v2 (copying v1 sessions over on
	// upgrade); 1.x has only the v1 tables.
	v2 := hasTable(db, "session_v2")
	table, sync := "session", syncOpenCodeSession
	if v2 {
		table, sync = "session_v2", syncOpenCodeV2
	}
	cols := `SELECT id, directory, coalesce(title, ''), time_updated FROM ` + table
	q := cols + ` WHERE parent_id IS NULL AND time_updated >= ?`
	args := []any{int64(0)}
	if days > 0 {
		args[0] = time.Now().AddDate(0, 0, -days).UnixMilli()
	}
	if sessionID != "" {
		q = cols + ` WHERE id = ?`
		args = []any{sessionID}
	}
	rows, err := db.Query(q+" ORDER BY time_updated", args...)
	if err != nil {
		return 0, fmt.Errorf("reading OpenCode sessions: %w", err)
	}
	type sess struct {
		id, dir, title string
		updated        int64
	}
	var list []sess
	for rows.Next() {
		var s sess
		if err := rows.Scan(&s.id, &s.dir, &s.title, &s.updated); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, s)
	}
	rows.Close()

	n := 0
	for _, s := range list {
		changed, err := sync(cfg, db, path, s.id, s.dir, s.title, s.updated)
		if err != nil {
			return n, fmt.Errorf("session %s: %w", s.id, err)
		}
		if changed {
			n++
		}
	}
	return n, nil
}

func syncOpenCodeSession(cfg *config.Config, db *sql.DB, path, id, dir, title string, updated int64) (bool, error) {
	s, err := Open(cfg, AgentOpenCode, id, path)
	if err != nil {
		return false, err
	}
	// Cursor: every part with time_updated <= cursor has been copied (ms).
	// Parts of assistant messages that are still being generated are skipped and
	// the cursor stays below them; parts copied beyond the cursor go in Seen.
	since, _ := strconv.ParseInt(s.State.Cursor, 10, 64)
	if s.State.Seen == nil {
		s.State.Seen = map[string]int64{}
	}
	rows, err := db.Query(`
SELECT p.id, p.time_created, p.time_updated, p.data, m.id, m.data
FROM part p JOIN message m ON m.id = p.message_id
WHERE p.session_id = ? AND p.time_updated > ?
ORDER BY m.time_created, p.time_created, p.id`, id, since)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	if s.State.Cwd == "" {
		s.State.Cwd = dir
	}
	if title != "" && title != s.State.Title {
		s.Add(Entry{Key: "title", Role: RoleTitle, Text: title, TS: time.UnixMilli(updated)})
	}
	changed := false
	maxDone, minPending := since, int64(-1)
	for rows.Next() {
		var pid, mid, pdata, mdata string
		var created, updated int64
		if err := rows.Scan(&pid, &created, &updated, &pdata, &mid, &mdata); err != nil {
			return false, err
		}
		if !openCodeMessageDone(mdata) {
			if minPending < 0 || updated < minPending {
				minPending = updated
			}
			continue
		}
		if s.State.Seen[pid] == updated {
			continue
		}
		changed = true
		s.State.Seen[pid] = updated
		if updated > maxDone {
			maxDone = updated
		}
		openCodeEntry(s, pid, mid, created, pdata, mdata)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	cursor := maxDone
	if minPending >= 0 && minPending-1 < cursor {
		cursor = minPending - 1
	}
	if cursor < since {
		cursor = since
	}
	s.State.Cursor = strconv.FormatInt(cursor, 10)
	for k, v := range s.State.Seen {
		if v <= cursor {
			delete(s.State.Seen, k)
		}
	}
	if !changed && title == s.State.Title {
		return false, nil
	}
	return true, s.Finish("")
}

// openCodeMessageDone: user messages are final; assistant ones once time.completed is set.
func openCodeMessageDone(mdata string) bool {
	var m struct {
		Role string `json:"role"`
		Time struct {
			Completed *int64 `json:"completed"`
		} `json:"time"`
	}
	if json.Unmarshal([]byte(mdata), &m) != nil {
		return false
	}
	return m.Role != "assistant" || m.Time.Completed != nil
}

func openCodeEntry(s *Session, partID, msgID string, created int64, pdata, mdata string) {
	var m struct {
		Role     string `json:"role"`
		ParentID string `json:"parentID"`
		Summary  any    `json:"summary"`
	}
	var p struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		Tool      string `json:"tool"`
		Synthetic bool   `json:"synthetic"`
		State     struct {
			Status string          `json:"status"`
			Input  json.RawMessage `json:"input"`
			Output json.RawMessage `json:"output"`
			Error  json.RawMessage `json:"error"`
		} `json:"state"`
	}
	if json.Unmarshal([]byte(mdata), &m) != nil || json.Unmarshal([]byte(pdata), &p) != nil {
		return
	}
	base := Entry{Key: partID, TS: time.UnixMilli(created)}

	switch p.Type {
	case "text":
		if m.Role == "user" {
			if p.Synthetic {
				base.Role = RoleMeta
			} else {
				base.Role = RoleUser
				base.TurnKey = msgID
			}
		} else {
			base.Role = RoleAssistant
		}
		base.Text = p.Text
		s.Add(base)
	case "tool":
		// Tool parts are rewritten as they go pending → running → completed;
		// only finished calls are copied (they come back with a newer time_updated).
		if p.State.Status != "completed" && p.State.Status != "error" {
			return
		}
		var in struct {
			FilePath string `json:"filePath"`
			Command  string `json:"command"`
		}
		_ = json.Unmarshal(p.State.Input, &in)
		use := base
		use.Key = partID + ":in"
		use.Role, use.Tool, use.Text = RoleToolUse, p.Tool, string(p.State.Input)
		if editTools[p.Tool] {
			use.File = in.FilePath
		}
		if shellTools[p.Tool] {
			use.Command = in.Command
		}
		s.Add(use)
		{
			res := base
			res.Key = partID + ":out"
			res.Role, res.Tool = RoleToolResult, p.Tool
			res.IsError = p.State.Status == "error"
			raw := p.State.Output
			if res.IsError && len(p.State.Error) > 0 {
				raw = p.State.Error
			}
			res.Text = rawText(raw)
			s.Add(res)
		}
	}
}

// rawText returns a JSON string's value, or the raw JSON otherwise.
func rawText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}
