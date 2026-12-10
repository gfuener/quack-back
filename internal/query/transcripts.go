package query

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/gfuener/quack-back/internal/text"
)

// TurnHit is a transcript turn matching a search.
type TurnHit struct {
	Agent     string    `json:"agent"`
	SessionID string    `json:"session_id"`
	TurnID    string    `json:"turn_id"`
	Repo      string    `json:"repo"`
	T         time.Time `json:"t"`
	Prompt    string    `json:"prompt"`
	Snippet   string    `json:"snippet"`
	Hits      int       `json:"matched_terms"`
	Terms     int       `json:"terms"`
}

// SearchOpts filters SearchTranscripts.
type SearchOpts struct {
	Repo  string
	Agent string
	Days  int
	Limit int
}

// SearchTranscripts does full-text search over raw transcripts and returns the
// best-matching turns, each with the prompt that started it and a snippet.
func (db *DB) SearchTranscripts(q string, o SearchOpts) ([]TurnHit, error) {
	terms := text.Terms(q, 12)
	if len(terms) == 0 {
		return nil, nil
	}
	if o.Limit <= 0 {
		o.Limit = 8
	}
	where := []string{"turn_id IS NOT NULL"}
	var args []any
	if o.Repo != "" {
		where = append(where, "repo = ?")
		args = append(args, o.Repo)
	}
	if o.Agent != "" {
		where = append(where, "agent = ?")
		args = append(args, o.Agent)
	}
	if o.Days > 0 {
		where = append(where, "t >= ?::TIMESTAMP")
		args = append(args, time.Now().UTC().AddDate(0, 0, -o.Days).Format("2006-01-02 15:04:05"))
	}
	hitExprs := make([]string, len(terms))
	quoted := make([]string, len(terms))
	for i, t := range terms {
		quoted[i] = regexp.QuoteMeta(t)
		hitExprs[i] = "(CASE WHEN regexp_matches(hay, ?) THEN 1 ELSE 0 END)"
	}
	var hargs []any
	for _, t := range quoted {
		hargs = append(hargs, `(^|[^a-z0-9])`+t)
	}
	snippetRe := `(?s).{0,160}(` + strings.Join(quoted, "|") + `).{0,280}`

	sqlText := fmt.Sprintf(`
WITH turns AS (
  SELECT agent, session_id, turn_id, any_value(repo) AS repo, min(t) AS t,
         arg_min(text, t) FILTER (WHERE role = 'user') AS prompt,
         lower(string_agg(coalesce(text, ''), ' ' ORDER BY t)) AS hay
  FROM transcripts WHERE %s
  GROUP BY agent, session_id, turn_id
), scored AS (
  SELECT *, (%s) AS hits FROM turns
)
SELECT agent, session_id, turn_id, coalesce(repo, ''), t, coalesce(prompt, ''),
       coalesce(regexp_extract(hay, ?), ''), hits
FROM scored WHERE hits > 0
ORDER BY hits DESC, t DESC LIMIT ?`, strings.Join(where, " AND "), strings.Join(hitExprs, " + "))
	args = append(append(args, hargs...), snippetRe, o.Limit)
	rows, err := db.Query(sqlText, args...)
	if err != nil {
		return nil, err
	}
	var out []TurnHit
	err = each(rows, func() error {
		var h TurnHit
		if err := rows.Scan(&h.Agent, &h.SessionID, &h.TurnID, &h.Repo, &h.T, &h.Prompt, &h.Snippet, &h.Hits); err != nil {
			return err
		}
		h.Terms = len(terms)
		h.Prompt = text.Trim(h.Prompt, 400)
		h.Snippet = strings.Join(strings.Fields(h.Snippet), " ")
		out = append(out, h)
		return nil
	})
	return out, err
}

// ContextPage is a slice of a session's full transcript.
type ContextPage struct {
	SessionID  string `json:"session_id"`
	Agent      string `json:"agent"`
	Repo       string `json:"repo"`
	Text       string `json:"text"`
	Offset     int    `json:"offset"`      // record offset this page starts at
	NextOffset int    `json:"next_offset"` // 0 when there is nothing more
	Total      int    `json:"total_records"`
}

// ResolveSession maps "sess-<id>", "turn-<id>", a session id or an unambiguous
// prefix to (session id, turn id).
func (db *DB) ResolveSession(ref string) (string, string, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case strings.HasPrefix(ref, "turn-"):
		var sid string
		err := db.QueryRow("SELECT session_id FROM events WHERE id = ?", ref).Scan(&sid)
		if err == nil && sid != "" {
			return sid, strings.TrimPrefix(ref, "turn-"), nil
		}
		var tid = strings.TrimPrefix(ref, "turn-")
		if err := db.QueryRow("SELECT session_id FROM transcripts WHERE turn_id = ? LIMIT 1", tid).Scan(&sid); err == nil {
			return sid, tid, nil
		}
		return "", "", fmt.Errorf("unknown turn %q", ref)
	case strings.HasPrefix(ref, "sess-"):
		ref = strings.TrimPrefix(ref, "sess-")
	}
	rows, err := db.Query(`SELECT DISTINCT session_id FROM transcripts WHERE starts_with(session_id, ?) LIMIT 2`, ref)
	if err != nil {
		return "", "", err
	}
	var ids []string
	_ = each(rows, func() error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	})
	switch len(ids) {
	case 0:
		return "", "", fmt.Errorf("no transcript for session %q (it may predate quackback or be outside transcript_days)", ref)
	case 1:
		return ids[0], "", nil
	}
	return "", "", fmt.Errorf("session prefix %q is ambiguous", ref)
}

var roleLabel = map[string]string{
	"user": "USER", "assistant": "ASSISTANT", "tool_use": "TOOL CALL", "tool_result": "TOOL RESULT",
	"summary": "COMPACTION SUMMARY", "title": "TITLE", "meta": "META",
}

// SessionContext renders a session's (or one turn's) full transcript, paged by
// maxChars so the calling agent can read it in chunks and decide what matters.
func (db *DB) SessionContext(ref string, offset, maxChars int, tail, includeMeta bool) (*ContextPage, error) {
	sid, tid, err := db.ResolveSession(ref)
	if err != nil {
		return nil, err
	}
	if maxChars <= 0 {
		maxChars = 40000
	}
	where := "session_id = ?"
	args := []any{sid}
	if tid != "" {
		where += " AND turn_id = ?"
		args = append(args, tid)
	}
	if !includeMeta {
		where += " AND role <> 'meta'"
	}
	rows, err := db.Query(fmt.Sprintf(`SELECT coalesce(agent,''), coalesce(repo,''), coalesce(turn_id,''), t,
	  coalesce(role,''), coalesce(tool,''), coalesce(text,''), coalesce(is_error, false)
	  FROM transcripts WHERE %s ORDER BY t, id`, where), args...)
	if err != nil {
		return nil, err
	}
	page := &ContextPage{SessionID: sid}
	var entries []string
	lastTurn := ""
	err = each(rows, func() error {
		var agent, repo, turn, role, tool, body string
		var t time.Time
		var isErr bool
		if err := rows.Scan(&agent, &repo, &turn, &t, &role, &tool, &body, &isErr); err != nil {
			return err
		}
		page.Agent, page.Repo = agent, repo
		var e strings.Builder
		if turn != lastTurn && role == "user" {
			fmt.Fprintf(&e, "\n=== turn %s · %s ===\n", turn, t.Format("2006-01-02 15:04"))
		}
		lastTurn = turn
		label := roleLabel[role]
		if tool != "" {
			label += " " + tool
		}
		if isErr {
			label += " (error)"
		}
		fmt.Fprintf(&e, "[%s] %s\n", label, strings.TrimRight(body, "\n"))
		entries = append(entries, e.String())
		return nil
	})
	if err != nil {
		return nil, err
	}
	page.Total = len(entries)
	if page.Total == 0 {
		return nil, sql.ErrNoRows
	}

	// Pick the window: forward from offset, or (tail) the most recent entries that fit.
	start, end := offset, offset
	if tail {
		end = len(entries)
		if offset > 0 && offset < end {
			end = offset // page further back: offset = where the previous tail page started
		}
		size := 0
		start = end
		for start > 0 && (size == 0 || size+len(entries[start-1]) <= maxChars) {
			start--
			size += len(entries[start])
		}
		if start > 0 {
			page.NextOffset = start
		}
	} else {
		if start >= len(entries) {
			start = len(entries)
		}
		size := 0
		for end = start; end < len(entries) && (size == 0 || size+len(entries[end]) <= maxChars); end++ {
			size += len(entries[end])
		}
		if end < len(entries) {
			page.NextOffset = end
		}
	}
	page.Offset = start
	header := fmt.Sprintf("Session %s · %s · %s · records %d-%d of %d\n", sid, page.Agent, page.Repo, start, end, page.Total)
	if page.NextOffset > 0 {
		if tail {
			header += fmt.Sprintf("(earlier context: call again with tail=true, offset=%d)\n", page.NextOffset)
		} else {
			header += fmt.Sprintf("(more: call again with offset=%d)\n", page.NextOffset)
		}
	}
	page.Text = header + strings.Join(entries[start:end], "")
	return page, nil
}

// SessionInfo describes a session found in the transcripts.
type SessionInfo struct {
	Agent      string    `json:"agent"`
	SessionID  string    `json:"session_id"`
	Repo       string    `json:"repo"`
	Cwd        string    `json:"cwd"`
	Title      string    `json:"title"`
	Started    time.Time `json:"started"`
	LastActive time.Time `json:"last_active"`
	Turns      int64     `json:"turns"`
	LastPrompt string    `json:"last_prompt"`
	Active     bool      `json:"active"` // activity in the last 15 minutes
	LikelySelf bool      `json:"likely_self,omitempty"`
}

// ListSessions lists sessions by recent activity, across all agents.
func (db *DB) ListSessions(repo, agent string, within time.Duration, limit int) ([]SessionInfo, error) {
	if limit <= 0 {
		limit = 10
	}
	where := "true"
	var args []any
	if repo != "" {
		where += " AND repo = ?"
		args = append(args, repo)
	}
	if agent != "" {
		where += " AND agent = ?"
		args = append(args, agent)
	}
	if within > 0 {
		where += " AND last_active >= ?::TIMESTAMP"
		args = append(args, time.Now().UTC().Add(-within).Format("2006-01-02 15:04:05"))
	}
	args = append(args, limit)
	rows, err := db.Query(fmt.Sprintf(`
WITH s AS (
  SELECT agent, session_id, any_value(repo) AS repo, any_value(cwd) AS cwd, min(t) AS started, max(t) AS last_active,
         count(DISTINCT turn_id) AS turns,
         arg_max(text, t) FILTER (WHERE role = 'user') AS last_prompt,
         arg_max(text, t) FILTER (WHERE role = 'title') AS title
  FROM transcripts GROUP BY agent, session_id
)
SELECT coalesce(agent,''), session_id, coalesce(repo,''), coalesce(cwd,''), coalesce(title,''), started, last_active,
       turns, coalesce(last_prompt,'')
FROM s WHERE %s ORDER BY last_active DESC LIMIT ?`, where), args...)
	if err != nil {
		return nil, err
	}
	var out []SessionInfo
	err = each(rows, func() error {
		var s SessionInfo
		if err := rows.Scan(&s.Agent, &s.SessionID, &s.Repo, &s.Cwd, &s.Title, &s.Started, &s.LastActive, &s.Turns, &s.LastPrompt); err != nil {
			return err
		}
		s.LastPrompt = text.FirstLine(s.LastPrompt, 200)
		s.Active = time.Since(s.LastActive) < 15*time.Minute
		out = append(out, s)
		return nil
	})
	return out, err
}
