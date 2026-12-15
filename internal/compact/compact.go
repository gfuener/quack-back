// Package compact rolls old raw JSONL into monthly Parquet and prunes old history.
//
// For each dataset (memories and transcripts), raw day-directories older than
// raw_days are merged into archive/<dataset>-YYYY-MM.parquet, keeping the latest
// version of each id. For memories, repeated errors (same repo + error
// signature + month) collapse into one row whose `occurrences` is the total.
// Rows older than archive_days (memories) / transcript_days (transcripts) are
// dropped. This is housekeeping only: queries read raw files too, so nothing
// waits on compaction to become searchable.
//
// Every write is a temp file + rename, and the whole run holds a lock file, so
// readers never see partial files and two compactions never overlap.
package compact

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/query"
)

// Result reports what a run did.
type Result struct {
	Skipped     string         `json:"skipped,omitempty"`
	Events      *DatasetResult `json:"events,omitempty"`
	Transcripts *DatasetResult `json:"transcripts,omitempty"`
	DryRun      bool           `json:"dry_run,omitempty"`
}

// DatasetResult reports what happened to one dataset.
type DatasetResult struct {
	CompactedDays []string `json:"compacted_days"`
	RawRows       int64    `json:"raw_rows"`
	ArchiveRows   int64    `json:"archive_rows"`
	MonthsWritten []string `json:"months_written"`
	MonthsRemoved []string `json:"months_removed"`
}

const stampFile = ".last-compact"

// Due reports whether compact_every_hours have passed since the last compaction.
func Due(cfg *config.Config) bool {
	every := time.Duration(cfg.CompactEvery) * time.Hour
	if every <= 0 {
		every = 24 * time.Hour
	}
	st, err := os.Stat(filepath.Join(cfg.Home, stampFile))
	return err != nil || time.Since(st.ModTime()) > every
}

// Run compacts and prunes both datasets. now is injectable for tests (zero = time.Now()).
func Run(cfg *config.Config, now time.Time, dryRun bool) (*Result, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	res := &Result{DryRun: dryRun}
	unlock, err := lock(cfg)
	if err != nil {
		res.Skipped = err.Error()
		return res, nil
	}
	defer unlock()

	if res.Events, err = runDataset(cfg, query.Events, cfg.ArchiveDays, eventsSQL(), now, dryRun); err != nil {
		return nil, fmt.Errorf("events: %w", err)
	}
	if res.Transcripts, err = runDataset(cfg, query.Transcripts, cfg.TranscriptDays, transcriptsSQL(), now, dryRun); err != nil {
		return nil, fmt.Errorf("transcripts: %w", err)
	}
	touch(cfg, dryRun)
	return res, nil
}

// runDataset merges raw day-dirs older than raw_days into monthly Parquet with
// compactQuery (which reads table src, binds the retention cutoff as its only
// parameter, and creates table compacted with a month column).
func runDataset(cfg *config.Config, ds query.Dataset, keepDays int, compactQuery string, now time.Time, dryRun bool) (*DatasetResult, error) {
	res := &DatasetResult{}
	rawCutoff := now.AddDate(0, 0, -cfg.RawDays).Format("2006-01-02")
	keepCutoff := now.AddDate(0, 0, -keepDays).Format("2006-01-02T15:04:05")
	today := now.Format("2006-01-02")

	var oldDirs, oldFiles []string
	entries, _ := os.ReadDir(ds.RawDir(cfg))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := time.Parse("2006-01-02", e.Name()); err != nil {
			continue
		}
		if e.Name() < rawCutoff && e.Name() < today {
			dir := filepath.Join(ds.RawDir(cfg), e.Name())
			oldDirs = append(oldDirs, dir)
			res.CompactedDays = append(res.CompactedDays, e.Name())
			files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
			for _, f := range files {
				if st, err := os.Stat(f); err == nil && st.Size() > 0 {
					oldFiles = append(oldFiles, f)
				}
			}
		}
	}
	archives := ds.ArchiveFiles(cfg)

	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	var parts []string
	if len(oldFiles) > 0 {
		parts = append(parts, ds.ReadJSONSQL(oldFiles))
	}
	if len(archives) > 0 {
		parts = append(parts, ds.ReadParquetSQL(archives))
	}
	if len(parts) == 0 {
		removeDirs(oldDirs, dryRun) // empty day dirs
		return res, nil
	}
	if len(oldFiles) == 0 { // only pruning could be needed
		var expired int64
		q := fmt.Sprintf("SELECT count(*) FROM (%s) WHERE ts < ?", ds.ReadParquetSQL(archives))
		if err := db.QueryRow(q, keepCutoff).Scan(&expired); err != nil {
			return nil, err
		}
		if expired == 0 {
			removeDirs(oldDirs, dryRun)
			return res, nil
		}
	}

	if _, err := db.Exec("CREATE TEMP TABLE src AS " + strings.Join(parts, " UNION ALL BY NAME ")); err != nil {
		return nil, fmt.Errorf("reading files to compact: %w", err)
	}
	if len(oldFiles) > 0 {
		if err := db.QueryRow(fmt.Sprintf("SELECT count(*) FROM (%s)", ds.ReadJSONSQL(oldFiles))).Scan(&res.RawRows); err != nil {
			return nil, err
		}
	}
	if _, err := db.Exec(compactQuery, keepCutoff); err != nil {
		return nil, fmt.Errorf("compacting: %w", err)
	}
	if err := db.QueryRow("SELECT count(*) FROM compacted").Scan(&res.ArchiveRows); err != nil {
		return nil, err
	}
	months := map[string]bool{}
	rows, err := db.Query("SELECT DISTINCT month FROM compacted ORDER BY 1")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			rows.Close()
			return nil, err
		}
		months[m] = true
		res.MonthsWritten = append(res.MonthsWritten, m)
	}
	rows.Close()
	prefix := ds.ArchivePrefix + "-"
	for _, a := range archives {
		m := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(a), prefix), ".parquet")
		if !months[m] {
			res.MonthsRemoved = append(res.MonthsRemoved, m)
		}
	}
	if dryRun {
		return res, nil
	}
	for _, m := range res.MonthsWritten {
		final := filepath.Join(cfg.ArchiveDir(), prefix+m+".parquet")
		tmp := final + ".tmp"
		q := fmt.Sprintf("COPY (SELECT %s FROM compacted WHERE month = %s ORDER BY ts) TO %s (FORMAT parquet, COMPRESSION zstd)",
			ds.ColumnNames(), query.Lit(m), query.Lit(tmp))
		if _, err := db.Exec(q); err != nil {
			os.Remove(tmp)
			return nil, fmt.Errorf("writing %s: %w", final, err)
		}
		_ = os.Chmod(tmp, 0o600)
		if err := os.Rename(tmp, final); err != nil {
			return nil, err
		}
	}
	for _, m := range res.MonthsRemoved {
		_ = os.Remove(filepath.Join(cfg.ArchiveDir(), prefix+m+".parquet"))
	}
	removeDirs(oldDirs, false)
	return res, nil
}

// transcriptsSQL keeps the latest copy of each record and drops expired ones.
func transcriptsSQL() string {
	return `
CREATE TEMP TABLE compacted AS
SELECT *, substr(ts, 1, 7) AS month FROM src
WHERE id IS NOT NULL AND ts IS NOT NULL AND ts >= ?
QUALIFY row_number() OVER (PARTITION BY id ORDER BY ts DESC, length(text) DESC) = 1`
}

// eventsSQL dedups by id (latest wins), collapses errors per month+repo+signature,
// and drops rows older than the retention cutoff (bound as the single parameter).
func eventsSQL() string {
	var agg []string
	for _, c := range query.Columns {
		switch c[0] {
		case "occurrences":
			agg = append(agg, "sum(coalesce(occurrences, 1))::BIGINT AS occurrences")
		case "ts":
			agg = append(agg, "max(ts) AS ts")
		default:
			agg = append(agg, fmt.Sprintf("arg_max(%s, ts) AS %s", c[0], c[0]))
		}
	}
	cols := query.ColumnNames()
	return fmt.Sprintf(`
CREATE TEMP TABLE compacted AS
WITH live AS (
  SELECT * FROM src WHERE id IS NOT NULL AND ts IS NOT NULL AND ts >= ?
), dedup AS (
  SELECT * FROM live QUALIFY row_number() OVER (PARTITION BY id ORDER BY ts DESC) = 1
), keep AS (
  SELECT %s FROM dedup WHERE kind IS DISTINCT FROM 'error' OR error_sig IS NULL
), errs AS (
  SELECT %s FROM dedup WHERE kind = 'error' AND error_sig IS NOT NULL
  GROUP BY substr(ts, 1, 7), coalesce(repo, ''), error_sig
)
SELECT *, substr(ts, 1, 7) AS month FROM (SELECT * FROM keep UNION ALL BY NAME SELECT * FROM errs)`,
		cols, strings.Join(agg, ", "))
}

func lock(cfg *config.Config) (func(), error) {
	path := filepath.Join(cfg.Home, ".compact.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		// A lock older than an hour is from a crashed run.
		if st, serr := os.Stat(path); serr == nil && time.Since(st.ModTime()) > time.Hour {
			_ = os.Remove(path)
			f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("another compaction is running")
	}
	fmt.Fprintf(f, "%d\n", os.Getpid())
	f.Close()
	return func() { _ = os.Remove(path) }, nil
}

func removeDirs(dirs []string, dryRun bool) {
	if dryRun {
		return
	}
	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}

func touch(cfg *config.Config, dryRun bool) {
	if !dryRun {
		_ = os.WriteFile(filepath.Join(cfg.Home, stampFile), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
	}
}

// Lock takes the compaction lock, for other commands that rewrite archive files.
func Lock(cfg *config.Config) (func(), error) { return lock(cfg) }
