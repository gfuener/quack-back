package capture

import (
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/gfuener/quack-back/internal/config"
)

// OpenCode 2.x stores sessions in session_v2 and session_message. Each message
// row has a per-session seq and a type (user, assistant, system, idle, ...).
// An assistant row is one step made of text items and tool calls: messages
// written by 2.x keep them as rows in session_part (ordered by ordinal), while
// messages migrated from 1.x hold the same items inline in data.content. On
// upgrade OpenCode copies v1 sessions over, keeping session, message and tool
// call IDs.

const seqCursorPrefix = "seq:"

type ocV2Message struct {
	id      string
	typ     string
	parts   []string // session_part data, by ordinal
	seq     int64
	created int64
	updated int64
	data    string
}

func syncOpenCodeV2(cfg *config.Config, db *sql.DB, path, id, dir, title string, updated int64) (bool, error) {
	s, err := Open(cfg, AgentOpenCode, id, path)
	if err != nil {
		return false, err
	}
	after := int64(-1)
	// A session first captured by the v1 reader has a time cursor. Skip what
	// v1 already copied so the switch to v2 doesn't duplicate it.
	var v1Done func(m ocV2Message) bool
	if c := s.State.Cursor; strings.HasPrefix(c, seqCursorPrefix) {
		after, _ = strconv.ParseInt(strings.TrimPrefix(c, seqCursorPrefix), 10, 64)
	} else if c != "" {
		v1Done, err = openCodeV1Handoff(db, id, c, s.State.Seen)
		if err != nil {
			return false, err
		}
	}

	rows, err := db.Query(`SELECT id, type, seq, time_created, time_updated, data
FROM session_message WHERE session_id = ? AND seq > ? ORDER BY seq`, id, after)
	if err != nil {
		return false, err
	}
	var msgs []ocV2Message
	for rows.Next() {
		var m ocV2Message
		if err := rows.Scan(&m.id, &m.typ, &m.seq, &m.created, &m.updated, &m.data); err != nil {
			rows.Close()
			return false, err
		}
		msgs = append(msgs, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(msgs) > 0 {
		if err := loadOpenCodeV2Parts(db, id, msgs); err != nil {
			return false, err
		}
	}

	if s.State.Cwd == "" {
		s.State.Cwd = dir
	}
	titleChanged := title != "" && title != s.State.Title
	if titleChanged {
		s.Add(Entry{Key: "title", Role: RoleTitle, Text: title, TS: time.UnixMilli(updated)})
	}
	changed := false
	last := after
	for i, m := range msgs {
		if v1Done != nil && v1Done(m) {
			last = m.seq
			continue
		}
		if m.typ == "assistant" && !openCodeV2Done(m.data) && !openCodeV2Superseded(msgs[i+1:]) {
			break // still being generated: stop here and pick it up next sync
		}
		if openCodeV2Entries(s, m) {
			changed = true
		}
		last = m.seq
	}
	if last >= 0 {
		s.State.Cursor = seqCursorPrefix + strconv.FormatInt(last, 10)
	}
	s.State.Seen = nil
	if !changed && !titleChanged {
		// Still save the cursor so a v1 handoff only happens once.
		return false, s.save()
	}
	return true, s.Finish("")
}

// openCodeV2Done: an assistant step is final once time.completed is set.
func openCodeV2Done(data string) bool {
	var m struct {
		Time struct {
			Completed *int64 `json:"completed"`
		} `json:"time"`
	}
	return json.Unmarshal([]byte(data), &m) == nil && m.Time.Completed != nil
}

// openCodeV2Superseded: an unfinished step followed by a new prompt or an idle
// event was abandoned (crash, cancel) and must not block capture forever.
func openCodeV2Superseded(later []ocV2Message) bool {
	for _, m := range later {
		if m.typ == "user" || m.typ == "idle" {
			return true
		}
	}
	return false
}

func openCodeV2Entries(s *Session, m ocV2Message) bool {
	ts := time.UnixMilli(m.created)
	switch m.typ {
	case "user":
		var d struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(m.data), &d) != nil || d.Text == "" {
			return false
		}
		s.Add(Entry{Key: m.id, TS: ts, Role: RoleUser, Text: d.Text, TurnKey: m.id})
		return true
	case "system":
		var d struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(m.data), &d) != nil || d.Text == "" {
			return false
		}
		s.Add(Entry{Key: m.id, TS: ts, Role: RoleMeta, Text: d.Text})
		return true
	case "assistant":
		var d struct {
			Content []ocV2Item      `json:"content"`
			Error   json.RawMessage `json:"error"`
		}
		if json.Unmarshal([]byte(m.data), &d) != nil {
			return false
		}
		items := d.Content
		if len(m.parts) > 0 {
			items = items[:0]
			for _, p := range m.parts {
				var it ocV2Item
				if json.Unmarshal([]byte(p), &it) == nil {
					items = append(items, it)
				}
			}
		}
		added := false
		for i, c := range items {
			key := m.id + ":" + strconv.Itoa(i)
			switch c.Type {
			case "text":
				if c.Text == "" {
					continue
				}
				s.Add(Entry{Key: key, TS: ts, Role: RoleAssistant, Text: c.Text})
				added = true
			case "tool":
				if c.State.Status != "completed" && c.State.Status != "error" {
					continue
				}
				if c.ID != "" {
					key = m.id + ":" + c.ID
				}
				var in struct {
					FilePath string `json:"filePath"`
					Command  string `json:"command"`
				}
				_ = json.Unmarshal(c.State.Input, &in)
				use := Entry{Key: key + ":in", TS: ts, Role: RoleToolUse, Tool: c.Name, Text: string(c.State.Input)}
				if editTools[c.Name] {
					use.File = in.FilePath
				}
				if shellTools[c.Name] {
					use.Command = in.Command
				}
				s.Add(use)
				res := Entry{Key: key + ":out", TS: ts, Role: RoleToolResult, Tool: c.Name,
					IsError: c.State.Status == "error" || (c.State.Metadata.Exit != nil && *c.State.Metadata.Exit != 0)}
				if c.State.Status == "error" {
					res.Text = errorText(c.State.Error)
				} else {
					var parts []string
					for _, p := range c.State.Content {
						if p.Type == "text" {
							parts = append(parts, p.Text)
						}
					}
					res.Text = strings.Join(parts, "\n")
				}
				s.Add(res)
				added = true
			}
		}
		if len(d.Error) > 0 && string(d.Error) != "null" {
			s.Add(Entry{Key: m.id + ":error", TS: ts, Role: RoleAssistant, Text: "[error] " + errorText(d.Error)})
			added = true
		}
		return added
	}
	return false
}

// ocV2Item is one text item or tool call of an assistant step.
type ocV2Item struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	State struct {
		Status  string          `json:"status"`
		Input   json.RawMessage `json:"input"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Error    json.RawMessage `json:"error"`
		Metadata struct {
			Exit *int `json:"exit"`
		} `json:"metadata"`
	} `json:"state"`
}

// loadOpenCodeV2Parts attaches session_part rows to their messages.
func loadOpenCodeV2Parts(db *sql.DB, sessionID string, msgs []ocV2Message) error {
	if !hasTable(db, "session_part") {
		return nil
	}
	byID := make(map[string]*ocV2Message, len(msgs))
	for i := range msgs {
		byID[msgs[i].id] = &msgs[i]
	}
	rows, err := db.Query(`SELECT p.message_id, p.data FROM session_part p
JOIN session_message m ON m.id = p.message_id
WHERE p.session_id = ? AND m.seq >= ? ORDER BY p.message_id, p.ordinal`, sessionID, msgs[0].seq)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var mid, data string
		if err := rows.Scan(&mid, &data); err != nil {
			return err
		}
		if m := byID[mid]; m != nil {
			m.parts = append(m.parts, data)
		}
	}
	return rows.Err()
}

// errorText returns an error's message: v2 errors are {type, message} objects,
// v1 errors were plain strings.
func errorText(raw json.RawMessage) string {
	var e struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Message != "" {
		return e.Message
	}
	return rawText(raw)
}

// openCodeV1Handoff reports which v2 messages the v1 reader already copied,
// using the v1 cursor (a part time_updated in ms) and Seen map. A message is
// done when every one of its v1 parts was copied. If OpenCode has dropped the
// v1 tables, it falls back to the message's update time.
func openCodeV1Handoff(db *sql.DB, sessionID, cursor string, seen map[string]int64) (func(ocV2Message) bool, error) {
	since, _ := strconv.ParseInt(cursor, 10, 64)
	if !hasTable(db, "part") {
		return func(m ocV2Message) bool { return m.created <= since }, nil
	}
	rows, err := db.Query(`SELECT id, message_id, time_updated FROM part WHERE session_id = ?`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	done := map[string]bool{}
	for rows.Next() {
		var pid, mid string
		var upd int64
		if err := rows.Scan(&pid, &mid, &upd); err != nil {
			return nil, err
		}
		copied := upd <= since || seen[pid] == upd
		if prev, ok := done[mid]; ok {
			done[mid] = prev && copied
		} else {
			done[mid] = copied
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return func(m ocV2Message) bool {
		if d, ok := done[m.id]; ok {
			return d
		}
		// Messages v1 never had: the migration appends a system note created
		// before the v1 cursor (but updated just after it). Anything created
		// after the cursor is new.
		return m.created <= since
	}, nil
}

func hasTable(db *sql.DB, name string) bool {
	var n int
	_ = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return n > 0
}
