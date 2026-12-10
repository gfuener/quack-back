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

// v2 schema (OpenCode 2.x), trimmed to the columns quackback reads.
var openCodeV2Schema = []string{
	`CREATE TABLE session_v2 (id text PRIMARY KEY, parent_id text, directory text NOT NULL, title text, time_updated integer NOT NULL)`,
	`CREATE TABLE session_message (id text PRIMARY KEY, session_id text NOT NULL, type text NOT NULL, seq integer NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL)`,
	`CREATE TABLE session_part (message_id text NOT NULL, session_id text NOT NULL, ordinal integer NOT NULL, type text NOT NULL, call_id text, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL, PRIMARY KEY (message_id, ordinal))`,
}

func sqliteExec(t *testing.T, db *sql.DB) func(string, ...any) {
	return func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func TestOpenCodeV2Import(t *testing.T) {
	cfg := testCfg(t)
	db, err := sql.Open("sqlite", cfg.Sources.OpenCodeDB())
	if err != nil {
		t.Fatal(err)
	}
	exec := sqliteExec(t, db)
	for _, q := range append(openCodeV2Schema,
		`CREATE TABLE credential (id text, value text)`,
		`INSERT INTO credential VALUES ('c', 'sk-secret-value-that-must-not-leak-123456')`,
		`CREATE TABLE env_secret (id text, value text)`,
		`INSERT INTO env_secret VALUES ('e', 'ghp_envsecretthatmustnotleak0123456789')`) {
		exec(q)
	}
	now := time.Now().UnixMilli()
	msg := func(id, typ string, seq int64, data string) {
		exec(`INSERT INTO session_message VALUES (?, 'ses_2', ?, ?, ?, ?, ?)`, id, typ, seq, now-10000+seq*100, now-10000+seq*100, data)
	}
	exec(`INSERT INTO session_v2 VALUES ('ses_2', NULL, '/work/api', 'Rate limiter', ?)`, now)
	exec(`INSERT INTO session_v2 VALUES ('ses_child', 'ses_2', '/work/api', NULL, ?)`, now)
	msg("msg_u1", "user", 1, `{"text":"add a rate limiter to the gateway","files":[],"time":{"created":1}}`)
	msg("msg_a1", "assistant", 2, `{"time":{"created":2,"completed":3},"content":[
		{"type":"text","text":"Looking at the middleware."},
		{"type":"tool","id":"call_1","name":"bash","state":{"status":"completed","input":{"command":"go test ./gw/..."},"content":[{"type":"text","text":"ok gw 0.4s"}]}},
		{"type":"tool","id":"call_2","name":"edit","state":{"status":"error","input":{"filePath":"/work/api/gw/limit.go"},"error":{"type":"edit","message":"oldString not found in file"}}},
		{"type":"tool","id":"call_3","name":"edit","state":{"status":"completed","input":{"filePath":"/work/api/gw/limit.go"},"content":[{"type":"text","text":"Edit applied"}]}},
		{"type":"text","text":"Added a token bucket in gw/limit.go."}]}`)
	msg("msg_a2", "assistant", 3, `{"time":{"created":4},"content":[{"type":"text","text":"half-written step"}]}`) // generating
	msg("msg_sys", "system", 4, `{"text":"context compacted"}`)

	if n, err := ImportOpenCode(cfg, 1, ""); err != nil || n != 1 {
		t.Fatalf("import: n=%d err=%v", n, err)
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE text LIKE '%half-written%' OR text = 'context compacted'"); n != 0 {
		t.Fatal("capture must stop at an unfinished step")
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE role = 'tool_result' AND is_error AND text = 'oldString not found in file'"); n != 1 {
		t.Fatal("v2 error objects should be stored as their message")
	}
	// The step finishes; then it's copied once, along with what follows it.
	exec(`UPDATE session_message SET data = '{"time":{"created":4,"completed":5},"content":[{"type":"text","text":"half-written step, now done"}]}' WHERE id = 'msg_a2'`)
	for i := 0; i < 2; i++ {
		if _, err := ImportOpenCode(cfg, 1, ""); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE text = 'half-written step, now done'"); n != 1 {
		t.Fatalf("finished step should be copied once, got %d", n)
	}
	// An abandoned step (a new prompt arrived after it) must not block capture.
	msg("msg_a3", "assistant", 5, `{"time":{"created":6},"content":[{"type":"text","text":"cut off"}]}`)
	msg("msg_u2", "user", 6, `{"text":"also log rejected requests","time":{"created":7}}`)
	if _, err := ImportOpenCode(cfg, 1, ""); err != nil {
		t.Fatal(err)
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE text = 'also log rejected requests'"); n != 1 {
		t.Fatal("capture blocked by an abandoned step")
	}
	// Messages written natively by 2.x keep their items in session_part.
	msg("msg_a4", "assistant", 7, `{"time":{"created":8,"completed":9},"content":[],"finish":"stop"}`)
	part := func(ord int, typ, data string) {
		exec(`INSERT INTO session_part VALUES ('msg_a4', 'ses_2', ?, ?, NULL, ?, ?, ?)`, ord, typ, now, now, data)
	}
	part(0, "tool", `{"type":"tool","id":"call_7","name":"shell","state":{"status":"completed","input":{"command":"go vet ./gw"},"content":[{"type":"text","text":"gw/limit.go:12: unreachable code"}],"metadata":{"exit":1}}}`)
	part(1, "text", `{"type":"text","text":"Logged rejections; vet flags one issue."}`)
	if _, err := ImportOpenCode(cfg, 1, ""); err != nil {
		t.Fatal(err)
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE text = 'Logged rejections; vet flags one issue.'"); n != 1 {
		t.Fatal("session_part items should be captured")
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE role = 'tool_result' AND tool = 'shell' AND is_error AND text LIKE '%unreachable%'"); n != 1 {
		t.Fatal("a non-zero exit code should mark the tool result as an error")
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE session_id = 'ses_child'"); n != 0 {
		t.Fatal("sub-agent sessions are skipped")
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE text LIKE '%sk-secret%' OR text LIKE '%ghp_env%'"); n != 0 {
		t.Fatal("credentials leaked")
	}
	qdb, _ := query.Open(cfg)
	defer qdb.Close()
	turn, _ := qdb.Get("turn-msg_u1")
	if turn == nil || !strings.Contains(turn.Details, "go test ./gw/...") || len(turn.Files) != 1 || turn.Files[0] != "gw/limit.go" {
		t.Fatalf("turn: %+v", turn)
	}
}

// Upgrading OpenCode 1.x -> 2.x copies sessions into the v2 tables with the
// same IDs. quackback must carry on from where the v1 reader stopped, without
// copying the session a second time.
func TestOpenCodeV1ToV2Handoff(t *testing.T) {
	cfg := testCfg(t)
	db, err := sql.Open("sqlite", cfg.Sources.OpenCodeDB())
	if err != nil {
		t.Fatal(err)
	}
	exec := sqliteExec(t, db)
	exec(`CREATE TABLE session (id text PRIMARY KEY, parent_id text, directory text NOT NULL, title text NOT NULL, time_updated integer NOT NULL)`)
	exec(`CREATE TABLE message (id text PRIMARY KEY, session_id text NOT NULL, time_created integer NOT NULL, data text NOT NULL)`)
	exec(`CREATE TABLE part (id text PRIMARY KEY, message_id text NOT NULL, session_id text NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL)`)
	now := time.Now().UnixMilli()
	exec(`INSERT INTO session VALUES ('ses_1', NULL, '/work/app', 'Login test', ?)`, now-9000)
	exec(`INSERT INTO message VALUES ('m1', 'ses_1', ?, '{"role":"user","time":{"created":1}}')`, now-9000)
	exec(`INSERT INTO message VALUES ('m2', 'ses_1', ?, '{"role":"assistant","parentID":"m1","time":{"created":2,"completed":3}}')`, now-8000)
	exec(`INSERT INTO part VALUES ('p1', 'm1', 'ses_1', ?, ?, '{"type":"text","text":"why is login flaky"}')`, now-9000, now-9000)
	exec(`INSERT INTO part VALUES ('p2', 'm2', 'ses_1', ?, ?, '{"type":"tool","tool":"bash","callID":"call_9","state":{"status":"completed","input":{"command":"npm test"},"output":"1 failed"}}')`, now-8000, now-7900)
	exec(`INSERT INTO part VALUES ('p3', 'm2', 'ses_1', ?, ?, '{"type":"text","text":"A race on the submit button."}')`, now-7800, now-7700)
	if _, err := ImportOpenCode(cfg, 1, ""); err != nil {
		t.Fatal(err)
	}
	before := count(t, cfg, "SELECT count(*) FROM transcripts WHERE session_id = 'ses_1'")

	// OpenCode upgrades: same IDs in the v2 tables, then the user keeps going.
	for _, q := range openCodeV2Schema {
		exec(q)
	}
	exec(`INSERT INTO session_v2 VALUES ('ses_1', NULL, '/work/app', 'Login test', ?)`, now)
	exec(`INSERT INTO session_message VALUES ('m1', 'ses_1', 'user', 0, ?, ?, '{"text":"why is login flaky"}')`, now-9000, now-9000)
	exec(`INSERT INTO session_message VALUES ('m2', 'ses_1', 'assistant', 1, ?, ?, '{"time":{"created":2,"completed":3},"content":[{"type":"tool","id":"call_9","name":"bash","state":{"status":"completed","input":{"command":"npm test"},"content":[{"type":"text","text":"1 failed"}]}},{"type":"text","text":"A race on the submit button."}]}')`, now-8000, now-7700)
	// As in real upgrades: the migration's system note is created before the
	// last v1 part but updated a few ms after it.
	exec(`INSERT INTO session_message VALUES ('sys1', 'ses_1', 'system', 2, ?, ?, '{"text":"migrated note"}')`, now-7750, now-7697)
	exec(`INSERT INTO session_message VALUES ('m3', 'ses_1', 'user', 3, ?, ?, '{"text":"now fix it"}')`, now-1000, now-1000)
	for i := 0; i < 2; i++ {
		if _, err := ImportOpenCode(cfg, 1, ""); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE text IN ('why is login flaky', 'A race on the submit button.', '1 failed')"); n != 3 {
		t.Fatalf("v1 content should appear once each after the upgrade, got %d", n)
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE text = 'migrated note'"); n != 0 {
		t.Fatal("messages from before the upgrade must not be re-copied")
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE session_id = 'ses_1'"); n != before+1 {
		t.Fatalf("expected only the new prompt to be added: before=%d after=%d", before, n)
	}
}
