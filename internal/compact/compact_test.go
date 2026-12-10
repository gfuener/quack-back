package compact_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gfuener/quack-back/internal/compact"
	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/store"
)

func add(t *testing.T, cfg *config.Config, at time.Time, in store.Input) {
	t.Helper()
	in.Repo, in.Branch, in.Cwd, in.Now = "acme/app", "main", t.TempDir(), at
	if _, err := store.Append(cfg, in); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, cfg *config.Config, where string) int64 {
	t.Helper()
	db, err := query.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int64
	if err := db.QueryRow("SELECT coalesce(sum(occurrences), 0) FROM events WHERE " + where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCompactAndPrune(t *testing.T) {
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.RawDays, cfg.ArchiveDays = 7, 90
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	old := now.AddDate(0, 0, -20)      // compacted into the archive
	ancient := now.AddDate(0, 0, -200) // dropped entirely
	recent := now.AddDate(0, 0, -1)    // stays raw

	for i := 0; i < 4; i++ {
		add(t, cfg, old.Add(time.Duration(i)*time.Minute), store.Input{Kind: "error", SessionID: "s1",
			Command: "make", ErrorText: "ld: library not found for -lssl"})
	}
	add(t, cfg, old, store.Input{Kind: "fix", Summary: "brew install openssl and set LDFLAGS"})
	add(t, cfg, ancient, store.Input{Kind: "note", Summary: "ancient history"})
	add(t, cfg, recent, store.Input{Kind: "note", Summary: "fresh"})

	before := count(t, cfg, "kind = 'error'")
	res, err := compact.Run(cfg, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Events.CompactedDays) != 2 {
		t.Fatalf("compacted days: %v", res.Events.CompactedDays)
	}
	if got := count(t, cfg, "kind = 'error'"); got != before {
		t.Fatalf("error occurrences changed: %d -> %d", before, got)
	}
	db, _ := query.Open(cfg)
	var errRows int64
	_ = db.QueryRow("SELECT count(*) FROM events WHERE kind = 'error'").Scan(&errRows)
	db.Close()
	if errRows != 1 {
		t.Fatalf("errors should collapse to 1 row, got %d", errRows)
	}
	if count(t, cfg, "summary = 'ancient history'") != 0 {
		t.Fatal("ancient event should be pruned")
	}
	if count(t, cfg, "summary = 'fresh'") != 1 || count(t, cfg, "kind = 'fix'") != 1 {
		t.Fatal("fresh/fix events lost")
	}
	if _, err := os.Stat(filepath.Join(cfg.ArchiveDir(), "events-2026-05.parquet")); err != nil {
		t.Fatalf("archive file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.EventsDir(), old.Format("2006-01-02"))); !os.IsNotExist(err) {
		t.Fatal("compacted raw dir should be removed")
	}

	// Idempotent: a second run changes nothing.
	if _, err := compact.Run(cfg, now, false); err != nil {
		t.Fatal(err)
	}
	if got := count(t, cfg, "kind = 'error'"); got != before {
		t.Fatalf("second run changed counts: %d -> %d", before, got)
	}

	// Much later, the archive ages out completely.
	if _, err := compact.Run(cfg, now.AddDate(1, 0, 0), false); err != nil {
		t.Fatal(err)
	}
	if files := query.ArchiveFiles(cfg); len(files) != 0 {
		t.Fatalf("archive should be empty, got %v", files)
	}
}
