package forget

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"

	"github.com/gfuener/quack-back/internal/capture"
	"github.com/gfuener/quack-back/internal/compact"
	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/store"
)

const secret = "Project-Bluebird-42" // not token-shaped: default redaction would already mask an sk-... key

// setup stores two sessions, A and B, each with one old turn (compacted into
// Parquet) and one recent turn (raw JSONL). The secret appears in both layers.
func setup(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Sources = config.Sources{ClaudeProjectsDir: t.TempDir(), OpenCodeDBPath: filepath.Join(t.TempDir(), "none.db"), CodexSessionsDir: t.TempDir()}
	cfg.RawDays = 1
	now := time.Now()
	for _, sid := range []string{"sess-A-1111", "sess-B-2222"} {
		for _, at := range []time.Time{now.AddDate(0, 0, -10), now} {
			s, err := capture.Open(cfg, "claude-code", sid, "/src/"+sid)
			if err != nil {
				t.Fatal(err)
			}
			key := at.Format("0102")
			s.Add(capture.Entry{Key: key + "u", TS: at, Role: capture.RoleUser, Text: "deploy with token " + secret, Cwd: "/work/app"})
			s.Add(capture.Entry{Key: key + "e", TS: at, Role: capture.RoleToolUse, Tool: "Edit", File: "/work/app/" + secret + ".env", Text: "{}"})
			s.Add(capture.Entry{Key: key + "a", TS: at, Role: capture.RoleAssistant, Text: "deployed"})
			if err := s.Finish(""); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.Append(cfg, store.Input{Kind: store.KindNote, Summary: "note in " + sid, SessionID: sid, Cwd: "/work/app"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := compact.Run(cfg, now, false); err != nil {
		t.Fatal(err)
	}
	if len(query.Events.ArchiveFiles(cfg)) == 0 || len(query.Transcripts.ArchiveFiles(cfg)) == 0 {
		t.Fatal("setup should produce archives")
	}
	return cfg
}

func count(t *testing.T, cfg *config.Config, q string) int {
	t.Helper()
	db, err := query.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestForgetSessions(t *testing.T) {
	cfg := setup(t)
	before := count(t, cfg, "SELECT count(*) FROM transcripts WHERE session_id = 'sess-B-2222'")

	plan, err := Sessions(cfg, []string{"sess-A-1111"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Events == 0 || plan.Transcripts == 0 || plan.StateFiles != 1 {
		t.Fatalf("dry run should find events, transcripts and state: %+v", plan)
	}
	if count(t, cfg, "SELECT count(*) FROM transcripts WHERE session_id = 'sess-A-1111'") == 0 || store.IsForgotten(cfg, "sess-A-1111") {
		t.Fatal("a dry run must change nothing")
	}

	if _, err := Sessions(cfg, []string{"sess-A-1111"}, false); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT count(*) FROM transcripts WHERE session_id = 'sess-A-1111'",
		"SELECT count(*) FROM events WHERE session_id = 'sess-A-1111'",
	} {
		if n := count(t, cfg, q); n != 0 {
			t.Fatalf("%s: %d left", q, n)
		}
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE session_id = 'sess-B-2222'"); n != before {
		t.Fatalf("other session changed: %d -> %d", before, n)
	}
	if _, err := os.Stat(filepath.Join(cfg.Home, "state", "claude-code", "sess-A-1111.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("state file should be gone")
	}

	// It stays forgotten: hooks, manual records and re-imports store nothing.
	if _, err := store.Append(cfg, store.Input{Kind: store.KindNote, Summary: "x", SessionID: "sess-A-1111"}); !errors.Is(err, store.ErrForgotten) {
		t.Fatalf("append to forgotten session: %v", err)
	}
	s, _ := capture.Open(cfg, "claude-code", "sess-A-1111", "/src")
	s.Add(capture.Entry{Key: "late", TS: time.Now(), Role: capture.RoleUser, Text: "one more thing"})
	if err := s.Finish(""); err != nil {
		t.Fatal(err)
	}
	if n := count(t, cfg, "SELECT count(*) FROM transcripts WHERE session_id = 'sess-A-1111'"); n != 0 {
		t.Fatalf("forgotten session was captured again: %d", n)
	}
}

func TestForgetText(t *testing.T) {
	cfg := setup(t)
	if _, err := Text(cfg, "short", false); err == nil {
		t.Fatal("short strings must be refused")
	}
	hits := `SELECT (SELECT count(*) FROM transcripts WHERE contains(text, '` + secret + `'))
		+ (SELECT count(*) FROM events WHERE contains(summary, '` + secret + `') OR contains(coalesce(details, ''), '` + secret + `')
		   OR len(list_filter(files, lambda f: contains(f, '` + secret + `'))) > 0)`
	if count(t, cfg, hits) == 0 {
		t.Fatal("setup should store the secret")
	}
	res, err := Text(cfg, secret, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Events == 0 || res.Transcripts == 0 || res.StateFiles == 0 {
		t.Fatalf("expected changes everywhere: %+v", res)
	}
	if n := count(t, cfg, hits); n != 0 {
		t.Fatalf("secret still stored %d times", n)
	}
	if count(t, cfg, "SELECT count(*) FROM transcripts WHERE contains(text, '"+Placeholder+"')") == 0 {
		t.Fatal("placeholder missing")
	}
	files, _ := filepath.Glob(filepath.Join(cfg.Home, "state", "*", "*.json"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if strings.Contains(string(b), secret) {
			t.Fatalf("secret left in %s", f)
		}
	}
	// Nothing else lost.
	if n := count(t, cfg, "SELECT count(*) FROM events WHERE kind = 'note'"); n != 2 {
		t.Fatalf("notes: %d", n)
	}
}
