package capture

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/query"
)

func testCfg(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	cfg.Sources = config.Sources{
		ClaudeProjectsDir: filepath.Join(src, "claude"),
		OpenCodeDBPath:    filepath.Join(src, "opencode.db"),
		CodexSessionsDir:  filepath.Join(src, "codex"),
	}
	return cfg
}

func jl(t *testing.T, path string, lines ...any) {
	t.Helper()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		b, _ := json.Marshal(l)
		f.Write(append(b, '\n'))
	}
}

func count(t *testing.T, cfg *config.Config, q string, args ...any) int {
	t.Helper()
	db, err := query.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestClaudeIncrementalSync(t *testing.T) {
	cfg := testCfg(t)
	cwd := t.TempDir()
	path := filepath.Join(cfg.Sources.ClaudeProjects(), "proj", "s1.jsonl")
	ts := func(m int) string {
		return time.Now().Add(time.Duration(m-60) * time.Minute).UTC().Format(time.RFC3339Nano)
	}
	user := func(m int, pid, text string) map[string]any {
		return map[string]any{"type": "user", "promptId": pid, "timestamp": ts(m), "cwd": cwd, "gitBranch": "main",
			"message": map[string]any{"role": "user", "content": text}}
	}
	asst := func(m int, blocks ...map[string]any) map[string]any {
		return map[string]any{"type": "assistant", "timestamp": ts(m), "cwd": cwd, "message": map[string]any{"role": "assistant", "content": blocks}}
	}
	jl(t, path,
		user(1, "p1", "Add rate limiting to the API gateway"),
		asst(2, map[string]any{"type": "text", "text": "Looking at the middleware."},
			map[string]any{"type": "tool_use", "id": "t1", "name": "Edit", "input": map[string]any{"file_path": cwd + "/gw/limit.go"}},
			map[string]any{"type": "tool_use", "id": "t2", "name": "Bash", "input": map[string]any{"command": "go test ./gw/..."}}),
		map[string]any{"type": "user", "promptId": "p1", "timestamp": ts(3), "message": map[string]any{"role": "user",
			"content": []map[string]any{{"type": "tool_result", "tool_use_id": "t2", "content": "FAIL token bucket", "is_error": true}}}},
		map[string]any{"type": "attachment", "timestamp": ts(4), "attachment": map[string]any{"type": "queued_command", "prompt": "use a sliding window instead", "humanTurn": true}},
		map[string]any{"type": "ai-title", "aiTitle": "API gateway rate limiting"},
		map[string]any{"type": "ai-title", "aiTitle": "API gateway rate limiting"},
	)
	// A half-written line at the end must be left for the next sync.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"assistant","timestamp":"`)
	f.Close()

	if err := SyncClaude(cfg, path, "s1", "", ""); err != nil {
		t.Fatal(err)
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE role = 'title'"); n != 1 {
		t.Fatalf("repeated titles should be stored once, got %d", n)
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE role = 'user'"); n != 2 {
		t.Fatalf("want prompt + follow-up, got %d", n)
	}

	// Finish the partial line, add a second turn; re-syncing must not duplicate anything.
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(ts(5) + `","cwd":"` + cwd + `","message":{"role":"assistant","content":[{"type":"text","text":"Switched to a sliding window; tests pass."}]}}` + "\n")
	f.Close()
	jl(t, path, user(6, "p2", "Now document it in the README"))
	for i := 0; i < 2; i++ {
		if err := SyncClaude(cfg, path, "s1", "", "Documented the limiter in README.md."); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts"); n != 9 {
		t.Fatalf("want 9 transcript records, got %d", n)
	}
	if n := count(t, cfg, "SELECT count(*) FROM (SELECT DISTINCT id FROM transcripts)"); n != 9 {
		t.Fatal("duplicate transcript records")
	}

	db, _ := query.Open(cfg)
	defer db.Close()
	turn, err := db.Get("turn-p1")
	if err != nil || turn == nil {
		t.Fatalf("turn-p1 missing: %v", err)
	}
	for _, want := range []string{"sliding window; tests pass", "Follow-ups during the turn: use a sliding window", "go test ./gw/...", "1 tool errors"} {
		if !strings.Contains(turn.Details, want) {
			t.Errorf("turn details missing %q:\n%s", want, turn.Details)
		}
	}
	if len(turn.Files) != 1 || turn.Files[0] != "gw/limit.go" {
		t.Errorf("turn files: %v", turn.Files)
	}
	sess, _ := db.Get("sess-s1")
	if sess == nil || sess.Summary != "API gateway rate limiting" || !strings.Contains(sess.Details, "Where it ended: Documented the limiter") {
		t.Fatalf("session: %+v", sess)
	}

	// Full context reads back in order; tail mode gets the latest records first.
	page, err := db.SessionContext("sess-s1", 0, 0, false, false)
	if err != nil || !strings.Contains(page.Text, "[TOOL RESULT Bash (error)] FAIL token bucket") {
		t.Fatalf("context: %v\n%s", err, page.Text)
	}
	tail, _ := db.SessionContext("s1", 0, 60, true, false)
	if !strings.Contains(tail.Text, "document it in the README") || tail.NextOffset == 0 {
		t.Fatalf("tail page: %+v", tail)
	}
	hits, _ := db.SearchTranscripts("token bucket", query.SearchOpts{})
	if len(hits) != 1 || hits[0].TurnID != "p1" || !strings.Contains(hits[0].Prompt, "rate limiting") {
		t.Fatalf("search: %+v", hits)
	}
	list, err := db.ListSessions("", "", 0, 5)
	if err != nil || len(list) != 1 || list[0].Title != "API gateway rate limiting" || list[0].Turns != 2 {
		t.Fatalf("sessions: %+v %v", list, err)
	}
	if list, err := db.ListSessions("", "", 3*time.Hour, 5); err != nil || len(list) != 1 {
		t.Fatalf("sessions within 3h: %+v %v", list, err)
	}
	if list, err := db.ListSessions("", "", time.Minute, 5); err != nil || len(list) != 0 {
		t.Fatalf("sessions within 1m should be empty: %+v %v", list, err)
	}
}

func TestOpenCodeImport(t *testing.T) {
	cfg := testCfg(t)
	db, err := sql.Open("sqlite", cfg.Sources.OpenCodeDB())
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE session (id text PRIMARY KEY, parent_id text, directory text NOT NULL, title text NOT NULL, time_updated integer NOT NULL)`,
		`CREATE TABLE message (id text PRIMARY KEY, session_id text NOT NULL, time_created integer NOT NULL, data text NOT NULL)`,
		`CREATE TABLE part (id text PRIMARY KEY, message_id text NOT NULL, session_id text NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL)`,
		// Credentials live in the same database; quackback must never read them.
		`CREATE TABLE credential (id text, value text)`,
		`INSERT INTO credential VALUES ('c', 'sk-secret-value-that-must-not-leak-123456')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UnixMilli()
	exec := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO session VALUES ('ses_1', NULL, '/work/app', 'Fix flaky login test', ?)`, now)
	exec(`INSERT INTO session VALUES ('ses_sub', 'ses_1', '/work/app', 'subagent', ?)`, now)
	exec(`INSERT INTO message VALUES ('m1', 'ses_1', ?, '{"role":"user","time":{"created":1}}')`, now-5000)
	exec(`INSERT INTO message VALUES ('m2', 'ses_1', ?, '{"role":"assistant","parentID":"m1","time":{"created":2,"completed":3}}')`, now-4000)
	exec(`INSERT INTO message VALUES ('m3', 'ses_1', ?, '{"role":"assistant","parentID":"m1","time":{"created":4}}')`, now-1000) // still generating
	exec(`INSERT INTO part VALUES ('p1', 'm1', 'ses_1', ?, ?, '{"type":"text","text":"the login test is flaky on CI"}')`, now-5000, now-5000)
	exec(`INSERT INTO part VALUES ('p2', 'm2', 'ses_1', ?, ?, '{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"npm test -- login"},"output":"1 failed: timeout waiting for #submit"}}')`, now-4000, now-3500)
	exec(`INSERT INTO part VALUES ('p3', 'm2', 'ses_1', ?, ?, '{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"/work/app/tests/login.spec.ts"},"output":"ok"}}')`, now-3400, now-3300)
	exec(`INSERT INTO part VALUES ('p4', 'm2', 'ses_1', ?, ?, '{"type":"text","text":"Added an explicit wait for the submit button."}')`, now-3200, now-3100)
	exec(`INSERT INTO part VALUES ('p5', 'm3', 'ses_1', ?, ?, '{"type":"text","text":"half-written resp"}')`, now-1000, now-900)

	if n, err := ImportOpenCode(cfg, 1, ""); err != nil || n != 1 {
		t.Fatalf("import: n=%d err=%v", n, err)
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE text LIKE '%half-written%'"); n != 0 {
		t.Fatal("in-progress message must not be copied yet")
	}
	// The response finishes; the next sync picks it up exactly once.
	exec(`UPDATE message SET data = '{"role":"assistant","parentID":"m1","time":{"created":4,"completed":5}}' WHERE id = 'm3'`)
	exec(`UPDATE part SET data = '{"type":"text","text":"half-written response, now complete"}', time_updated = ? WHERE id = 'p5'`, now-100)
	for i := 0; i < 2; i++ {
		if _, err := ImportOpenCode(cfg, 1, ""); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE text = 'half-written response, now complete'"); n != 1 {
		t.Fatalf("completed message should be copied once, got %d", n)
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE session_id = 'ses_sub'"); n != 0 {
		t.Fatal("sub-agent sessions are skipped")
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE text LIKE '%sk-secret%'"); n != 0 {
		t.Fatal("credentials leaked")
	}
	qdb, _ := query.Open(cfg)
	defer qdb.Close()
	turn, _ := qdb.Get("turn-m1")
	if turn == nil || turn.Agent != "opencode" || !strings.Contains(turn.Details, "now complete") ||
		!strings.Contains(turn.Details, "npm test -- login") || len(turn.Files) != 1 || turn.Files[0] != "tests/login.spec.ts" {
		t.Fatalf("turn: %+v", turn)
	}
}

func TestCodexImport(t *testing.T) {
	cfg := testCfg(t)
	path := filepath.Join(cfg.Sources.CodexSessions(), "2026", "12", "01", "rollout-2026-12-01T10-00-00-abc.jsonl")
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	item := func(p map[string]any) map[string]any {
		return map[string]any{"timestamp": ts, "type": "response_item", "payload": p}
	}
	jl(t, path,
		map[string]any{"timestamp": ts, "type": "session_meta", "payload": map[string]any{"id": "codex-1", "cwd": "/work/svc", "git": map[string]any{"branch": "dev"}}},
		item(map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "<environment_context>cwd</environment_context>"}}}),
		item(map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "bump the grpc version"}}}),
		item(map[string]any{"type": "function_call", "name": "shell", "call_id": "c1", "arguments": `{"command":["bash","-lc","go get google.golang.org/grpc@latest"]}`}),
		item(map[string]any{"type": "function_call_output", "call_id": "c1", "output": `{"output":"go: upgraded grpc","metadata":{"exit_code":0}}`}),
		item(map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "Bumped grpc to latest."}}}),
	)
	if n, err := ImportCodex(cfg, 1); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	db, _ := query.Open(cfg)
	defer db.Close()
	list, _ := db.ListSessions("", "codex", 0, 5)
	if len(list) != 1 || list[0].SessionID != "codex-1" || list[0].Agent != "codex" || list[0].Turns != 1 {
		t.Fatalf("sessions: %+v", list)
	}
	sess, _ := db.Get("sess-codex-1")
	if sess == nil || sess.Summary != "bump the grpc version" || !strings.Contains(sess.Details, "Bumped grpc") {
		t.Fatalf("session: %+v", sess)
	}
}
