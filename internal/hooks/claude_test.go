package hooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/store"
)

// isolated returns a config whose data dir and agent sources are all empty temp dirs,
// so tests never read the developer's real Claude Code / OpenCode / Codex sessions.
func isolated(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	cfg.Sources = config.Sources{ClaudeProjectsDir: src + "/claude", OpenCodeDBPath: src + "/opencode.db", CodexSessionsDir: src + "/codex"}
	return cfg
}

func run(t *testing.T, cfg *config.Config, p map[string]any) string {
	t.Helper()
	b, _ := json.Marshal(p)
	out, err := Run(cfg, b)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func events(t *testing.T, cfg *config.Config) []query.Hit {
	t.Helper()
	db, err := query.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hits, err := db.Recent("", []string{"error", "session", "fix"}, 100)
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func TestToolFailureCapture(t *testing.T) {
	cfg := isolated(t)
	cwd := t.TempDir()
	fail := func(cmd, errText string, interrupt bool) {
		run(t, cfg, map[string]any{"hook_event_name": "PostToolUseFailure", "session_id": "s1", "cwd": cwd,
			"tool_name": "Bash", "tool_input": map[string]any{"command": cmd}, "error": errText, "is_interrupt": interrupt})
	}
	fail("npm test", "Exit code 1\nError: Cannot find module 'express'", false)
	fail("grep -r foo .", "Exit code 1\n", false)                     // no match: not an error
	fail("cat a | grep foo", "Exit code 1\nsome short output", false) // grep at end of pipeline
	fail("sleep 100", "Exit code 130\n^C", false)                     // ctrl-c
	fail("npm run build", "Exit code 1\nError: boom", true)           // interrupted
	run(t, cfg, map[string]any{"hook_event_name": "PostToolUseFailure", "tool_name": "Edit", "error": "old_string not found"})

	evs := events(t, cfg)
	if len(evs) != 1 {
		t.Fatalf("want 1 captured error, got %d: %+v", len(evs), evs)
	}
	e := evs[0]
	if e.Command != "npm test" || e.Summary != "Error: Cannot find module 'express'" || e.ErrorSig == "" || e.Agent != "claude-code" {
		t.Fatalf("bad event: %+v", e)
	}
	if !strings.Contains(strings.Join(e.Tags, ","), "exit:1") {
		t.Fatalf("missing exit tag: %v", e.Tags)
	}
}

func TestSessionSummaryAndInjection(t *testing.T) {
	cfg := isolated(t)
	cwd := t.TempDir()
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"<command-name>/clear</command-name>"}}`,
		`{"type":"user","message":{"role":"user","content":"Make the CSV exporter handle unicode"}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","name":"Edit","input":{"file_path":"` + cwd + `/export/csv.go"}}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","is_error":true,"content":"x"}]}}`,
	}
	_ = os.WriteFile(tr, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	stop := map[string]any{"hook_event_name": "Stop", "session_id": "abc", "cwd": cwd, "transcript_path": tr,
		"last_assistant_message": "CSV export now writes UTF-8 with BOM."}
	run(t, cfg, stop)
	run(t, cfg, stop) // every turn rewrites the same summary
	stop["stop_hook_active"] = true
	run(t, cfg, stop) // ignored

	evs := events(t, cfg)
	if len(evs) != 1 || evs[0].ID != "sess-abc" {
		t.Fatalf("want one session summary, got %+v", evs)
	}
	s := evs[0]
	if s.Summary != "Make the CSV exporter handle unicode" || len(s.Files) != 1 || s.Files[0] != "export/csv.go" ||
		!strings.Contains(s.Details, "1 tool errors") || !strings.Contains(s.Details, "UTF-8 with BOM") {
		t.Fatalf("bad session summary: %+v", s)
	}

	// Injection: a strong match yields additionalContext, a weak one yields nothing.
	if _, err := store.Append(cfg, store.Input{Kind: "fix", Cwd: cwd, Outcome: "worked",
		Summary: "CSV exporter unicode bug: open the file with encoding utf-8-sig so Excel reads it"}); err != nil {
		t.Fatal(err)
	}
	out := run(t, cfg, map[string]any{"hook_event_name": "UserPromptSubmit", "cwd": cwd,
		"prompt": "the csv exporter mangles unicode characters again when opened in excel"})
	var o hookOutput
	if err := json.Unmarshal([]byte(out), &o); err != nil || !strings.Contains(o.HookSpecificOutput.AdditionalContext, "utf-8-sig") {
		t.Fatalf("expected injected context, got %q (%v)", out, err)
	}
	if out := run(t, cfg, map[string]any{"hook_event_name": "UserPromptSubmit", "cwd": cwd,
		"prompt": "write a haiku about kubernetes autoscaling please"}); out != "" {
		t.Fatalf("unrelated prompt should inject nothing, got %q", out)
	}
	cfg.Inject.Enabled = false
	if out := run(t, cfg, map[string]any{"hook_event_name": "UserPromptSubmit", "cwd": cwd,
		"prompt": "the csv exporter mangles unicode characters again"}); out != "" {
		t.Fatal("injection should respect inject.enabled = false")
	}
}

// TestNoSuggestionsForConversationalPrompts reproduces the real failure: a
// short conversational prompt ("sure you can set that up") whose few words
// each appear in ~10% of memories. One memory containing both used to count as
// a full match and get suggested. Now a match must share at least two words
// that are uncommon across the store, which a specific prompt still does.
func TestNoSuggestionsForConversationalPrompts(t *testing.T) {
	cfg := isolated(t)
	cwd := t.TempDir()
	topics := []string{"billing", "search", "onboarding", "metrics", "emails", "exports", "imports", "caching", "alerts", "reports"}
	add := func(kind, summary string) {
		if _, err := store.Append(cfg, store.Input{Kind: kind, Cwd: cwd, SessionID: "old", Summary: summary}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 60; i++ { // enough memories for word rarity to apply
		extra := map[int]string{0: " sure", 1: " set"}[i%10]
		add(store.KindTask, fmt.Sprintf("worked on %s%s", topics[i%len(topics)], extra))
	}
	add(store.KindTask, "sure, set the alert thresholds lower")
	add(store.KindFix, "Stripe webhook retries created duplicate charges; fixed with an idempotency key")

	ask := func(prompt string) string {
		return run(t, cfg, map[string]any{"hook_event_name": "UserPromptSubmit", "cwd": cwd, "session_id": "new", "prompt": prompt})
	}
	if out := ask("sure you can set that up"); out != "" {
		t.Fatalf("conversational prompt got suggestions:\n%s", out)
	}
	if out := ask("customers see duplicate charges again after stripe webhook retries"); !strings.Contains(out, "idempotency key") {
		t.Fatalf("specific prompt should get the fix, got:\n%s", out)
	}
}
