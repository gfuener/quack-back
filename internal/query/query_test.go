package query_test

import (
	"testing"
	"time"

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/store"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func add(t *testing.T, cfg *config.Config, in store.Input) *store.Event {
	t.Helper()
	if in.Repo == "" {
		in.Repo = "acme/app"
	}
	in.Branch = "main"
	in.Cwd = t.TempDir()
	ev, err := store.Append(cfg, in)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestEmptyStore(t *testing.T) {
	db, err := query.Open(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hits, err := db.Recall("anything at all", query.RecallOpts{})
	if err != nil || len(hits) != 0 {
		t.Fatalf("hits=%v err=%v", hits, err)
	}
	if _, err := db.Insights("", 30, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Stats(); err != nil {
		t.Fatal(err)
	}
}

func TestRecallRanksFixesBySignatureAndOutcome(t *testing.T) {
	cfg := testConfig(t)
	add(t, cfg, store.Input{Kind: "note", Summary: "jest config lives in package.json"})
	fix := add(t, cfg, store.Input{Kind: "fix", Summary: "added express to devDependencies",
		ErrorText: "Error: Cannot find module 'express'\n- /Users/a/x/app.js", Outcome: "worked"})
	bad := add(t, cfg, store.Input{Kind: "fix", Summary: "deleted node_modules and reinstalled express",
		ErrorText: "Error: Cannot find module 'express'"})
	add(t, cfg, store.Input{Kind: "outcome", Ref: bad.ID, Outcome: "reverted", Summary: "outcome: reverted"})

	db, err := query.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hits, err := db.Recall("Error: Cannot find module 'express' (from /home/b/y/server.js)", query.RecallOpts{CurrentRepo: "acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) < 2 {
		t.Fatalf("want >=2 hits, got %d", len(hits))
	}
	if hits[0].ID != fix.ID {
		t.Fatalf("worked fix should rank first, got %s (%s)", hits[0].ID, hits[0].Summary)
	}
	for _, h := range hits {
		if h.ID == bad.ID && h.Outcome != "reverted" {
			t.Fatalf("outcome event not folded in: %s", h.Outcome)
		}
		if h.Kind == "outcome" {
			t.Fatal("outcome events must not be returned")
		}
	}
}

func TestLatestVersionOfIDWins(t *testing.T) {
	cfg := testConfig(t)
	add(t, cfg, store.Input{ID: "sess-1", Kind: "session", Summary: "first draft", Now: time.Now().Add(-time.Minute)})
	add(t, cfg, store.Input{ID: "sess-1", Kind: "session", Summary: "final summary"})
	db, err := query.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hits, err := db.Recent("", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Summary != "final summary" {
		t.Fatalf("got %+v", hits)
	}
}

func TestFiltersAndInsights(t *testing.T) {
	cfg := testConfig(t)
	for i := 0; i < 3; i++ {
		add(t, cfg, store.Input{Kind: "error", Command: "go test ./...", SessionID: string(rune('a' + i)),
			ErrorText: "panic: runtime error: index out of range [3] with length 3", Files: []string{"internal/x.go"}})
	}
	add(t, cfg, store.Input{Kind: "fix", Repo: "other/repo", Summary: "index out of range fixed by bounds check"})

	db, err := query.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	hits, err := db.Recall("index out of range", query.RecallOpts{Repo: "other/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Repo != "other/repo" {
		t.Fatalf("repo filter failed: %+v", hits)
	}
	hits, err = db.Recall("index out of range", query.RecallOpts{Kinds: []string{"error"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 { // three identical errors collapse into one hit
		t.Fatalf("want 1 collapsed error hit, got %d", len(hits))
	}

	p, err := db.Insights("acme/app", 30, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.RecurringErrors) != 1 || p.RecurringErrors[0].Count != 3 || p.RecurringErrors[0].Sessions != 3 {
		t.Fatalf("recurring errors: %+v", p.RecurringErrors)
	}
	if len(p.FailingCommands) != 1 || p.FailingCommands[0].Command != "go test" {
		t.Fatalf("failing commands: %+v", p.FailingCommands)
	}
	if len(p.HotFiles) != 1 || p.HotFiles[0].Trouble != 3 {
		t.Fatalf("hot files: %+v", p.HotFiles)
	}
}
