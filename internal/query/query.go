// Package query reads raw JSONL + archived Parquet with an in-memory DuckDB.
package query

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	_ "github.com/duckdb/duckdb-go/v2" // registers the "duckdb" driver

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/store"
	"github.com/gfuener/quack-back/internal/text"
)

// Columns is the event schema as DuckDB types, in a fixed order.
var Columns = [][2]string{
	{"id", "VARCHAR"}, {"ts", "VARCHAR"}, {"agent", "VARCHAR"}, {"repo", "VARCHAR"},
	{"branch", "VARCHAR"}, {"cwd", "VARCHAR"}, {"session_id", "VARCHAR"}, {"kind", "VARCHAR"},
	{"summary", "VARCHAR"}, {"details", "VARCHAR"}, {"command", "VARCHAR"},
	{"files", "VARCHAR[]"}, {"tags", "VARCHAR[]"}, {"error_sig", "VARCHAR"},
	{"outcome", "VARCHAR"}, {"ref", "VARCHAR"}, {"occurrences", "BIGINT"},
}

// Dataset describes one stored data set: its schema and where its files live.
type Dataset struct {
	Name          string
	Columns       [][2]string
	RawDir        func(*config.Config) string
	ArchivePrefix string // archive/<prefix>-YYYY-MM.parquet
}

// Events is the memory index (sessions, turns, tasks, patterns, errors...).
var Events = Dataset{Name: "events", Columns: Columns, RawDir: (*config.Config).EventsDir, ArchivePrefix: "events"}

// TranscriptColumns is the raw transcript schema.
var TranscriptColumns = [][2]string{
	{"id", "VARCHAR"}, {"ts", "VARCHAR"}, {"agent", "VARCHAR"}, {"session_id", "VARCHAR"},
	{"turn_id", "VARCHAR"}, {"repo", "VARCHAR"}, {"cwd", "VARCHAR"}, {"role", "VARCHAR"},
	{"tool", "VARCHAR"}, {"text", "VARCHAR"}, {"is_error", "BOOLEAN"},
}

// Transcripts is the raw record of everything said and done in sessions.
var Transcripts = Dataset{Name: "transcripts", Columns: TranscriptColumns, RawDir: (*config.Config).TranscriptsDir, ArchivePrefix: "transcripts"}

// ColumnNames returns "id, ts, ..." for SELECT lists.
func (d Dataset) ColumnNames() string {
	names := make([]string, len(d.Columns))
	for i, c := range d.Columns {
		names[i] = c[0]
	}
	return strings.Join(names, ", ")
}

// ReadJSONSQL is a SELECT over JSONL files with the dataset's schema.
func (d Dataset) ReadJSONSQL(files []string) string {
	cols := make([]string, len(d.Columns))
	for i, c := range d.Columns {
		cols[i] = fmt.Sprintf("%s: '%s'", Lit(c[0]), c[1])
	}
	return fmt.Sprintf("SELECT %s FROM read_json(%s, format='newline_delimited', columns={%s}, ignore_errors=true)",
		d.ColumnNames(), LitList(files), strings.Join(cols, ", "))
}

// ReadParquetSQL is a SELECT over archive Parquet files.
func (d Dataset) ReadParquetSQL(files []string) string {
	return fmt.Sprintf("SELECT %s FROM read_parquet(%s, union_by_name=true)", d.ColumnNames(), LitList(files))
}

// EmptySQL selects zero rows with the dataset's schema.
func (d Dataset) EmptySQL() string {
	cols := make([]string, len(d.Columns))
	for i, c := range d.Columns {
		cols[i] = fmt.Sprintf("NULL::%s AS %s", c[1], c[0])
	}
	return "SELECT " + strings.Join(cols, ", ") + " WHERE false"
}

// RawFiles lists the dataset's non-empty raw JSONL files.
func (d Dataset) RawFiles(cfg *config.Config) []string {
	return nonEmpty(filepath.Join(d.RawDir(cfg), "*", "*.jsonl"))
}

// ArchiveFiles lists the dataset's archive Parquet files.
func (d Dataset) ArchiveFiles(cfg *config.Config) []string {
	return nonEmpty(filepath.Join(cfg.ArchiveDir(), d.ArchivePrefix+"-*.parquet"))
}

// UnionSQL selects every row of the dataset (raw + archive).
func (d Dataset) UnionSQL(cfg *config.Config) string {
	var parts []string
	if raw := d.RawFiles(cfg); len(raw) > 0 {
		parts = append(parts, d.ReadJSONSQL(raw))
	}
	if arch := d.ArchiveFiles(cfg); len(arch) > 0 {
		parts = append(parts, d.ReadParquetSQL(arch))
	}
	if len(parts) == 0 {
		return d.EmptySQL()
	}
	return strings.Join(parts, " UNION ALL BY NAME ")
}

// Lit quotes a string as a SQL literal.
func Lit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// LitList quotes a list of strings as a SQL list literal.
func LitList(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = Lit(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// Back-compat helpers for the events dataset.
func ColumnNames() string                      { return Events.ColumnNames() }
func ReadJSONSQL(files []string) string        { return Events.ReadJSONSQL(files) }
func ReadParquetSQL(files []string) string     { return Events.ReadParquetSQL(files) }
func RawFiles(cfg *config.Config) []string     { return Events.RawFiles(cfg) }
func ArchiveFiles(cfg *config.Config) []string { return Events.ArchiveFiles(cfg) }

func nonEmpty(pattern string) []string {
	matches, _ := filepath.Glob(pattern)
	var out []string
	for _, m := range matches {
		if st, err := os.Stat(m); err == nil && st.Size() > 0 {
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

// eventsView: latest row per id wins; outcome events are folded into the event they reference.
const eventsView = `
CREATE TEMP VIEW events AS
WITH dedup AS (
  SELECT * FROM all_rows WHERE id IS NOT NULL
  QUALIFY row_number() OVER (PARTITION BY id ORDER BY ts DESC) = 1
), oc AS (
  SELECT ref, arg_max(outcome, ts) AS outcome
  FROM dedup WHERE kind = 'outcome' AND ref IS NOT NULL GROUP BY ref
)
SELECT d.* EXCLUDE (outcome, occurrences),
       coalesce(oc.outcome, d.outcome, 'unknown') AS outcome,
       coalesce(d.occurrences, 1) AS occurrences,
       CAST(replace(d.ts, 'Z', '') AS TIMESTAMP) AS t
FROM dedup d LEFT JOIN oc ON oc.ref = d.id
WHERE d.kind IS DISTINCT FROM 'outcome' AND d.ts IS NOT NULL`

// DB is an in-memory DuckDB with an "events" view over all stored data.
type DB struct {
	*sql.DB
	cfg *config.Config
}

// Open builds the views. It is cheap: DuckDB scans the files lazily per query.
func Open(cfg *config.Config) (*DB, error) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // views are per-connection in an in-memory database
	if _, err := db.Exec("CREATE TEMP VIEW all_rows AS " + Events.UnionSQL(cfg)); err != nil {
		db.Close()
		return nil, fmt.Errorf("reading memory files: %w", err)
	}
	// Transcripts: latest copy of each record wins (re-imports and streaming updates).
	if _, err := db.Exec(`CREATE TEMP VIEW transcripts AS SELECT *, CAST(replace(ts, 'Z', '') AS TIMESTAMP) AS t FROM (` +
		Transcripts.UnionSQL(cfg) + `) QUALIFY row_number() OVER (PARTITION BY id ORDER BY ts DESC, length(text) DESC) = 1`); err != nil {
		db.Close()
		return nil, fmt.Errorf("reading transcript files: %w", err)
	}
	if _, err := db.Exec(eventsView); err != nil {
		db.Close()
		return nil, err
	}
	return &DB{DB: db, cfg: cfg}, nil
}

// Hit is an event returned by a query.
type Hit struct {
	store.Event
	T     time.Time `json:"t"`
	Score float64   `json:"score,omitempty"`
	// Recall only: how much of the query matched, in absolute terms. Evidence
	// sums the rarity (IDF) weights of the matched terms; Matched counts them.
	Evidence float64 `json:"-"`
	Matched  int     `json:"-"`
	// Rare counts matched query terms that are uncommon across the whole store
	// (see RareIDF), the best sign that a hit is about the same thing.
	Rare int `json:"-"`
	// Similarity is the semantic (embedding) similarity to the query, when
	// semantic search is on and this memory was among the closest.
	Similarity float64 `json:"similarity,omitempty"`
}

// RareIDF is the rarity weight from which a term counts as uncommon: found in
// at most about 1 in 20 memories (log(n/df) >= 3).
const RareIDF = 3.0

// hitCols selects a Hit; NULLs are coalesced so plain Go types can scan them.
const hitCols = `coalesce(id,''), coalesce(ts,''), coalesce(agent,''), coalesce(repo,''),
  coalesce(branch,''), coalesce(session_id,''), coalesce(kind,''), coalesce(summary,''),
  coalesce(details,''), coalesce(command,''), coalesce(to_json(files)::VARCHAR,'[]'),
  coalesce(to_json(tags)::VARCHAR,'[]'), coalesce(error_sig,''), coalesce(outcome,'unknown'),
  occurrences, t`

func scanHits(rows *sql.Rows, withScore bool) ([]Hit, error) {
	defer rows.Close()
	var out []Hit
	for rows.Next() {
		var h Hit
		var files, tags string
		var occ int64
		dest := []any{&h.ID, &h.TS, &h.Agent, &h.Repo, &h.Branch, &h.SessionID, &h.Kind,
			&h.Summary, &h.Details, &h.Command, &files, &tags, &h.ErrorSig, &h.Outcome, &occ, &h.T}
		if withScore {
			dest = append(dest, &h.Score, &h.Evidence, &h.Matched, &h.Rare, &h.Similarity)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(files), &h.Files)
		_ = json.Unmarshal([]byte(tags), &h.Tags)
		h.Occurrences = int(occ)
		h.Score = math.Round(h.Score*100) / 100
		out = append(out, h)
	}
	return out, rows.Err()
}

// RecallOpts filters / tunes Recall.
type RecallOpts struct {
	Repo         string // only this repo ("" = all repos)
	CurrentRepo  string // boosts results from this repo
	Days         int    // only the last N days (0 = all)
	Limit        int
	Kinds        []string // only these kinds
	ExcludeKinds []string
	Now          time.Time
	// Semantic: memory id -> embedding similarity, from semantic search. These
	// memories are always candidates, and the final order fuses the keyword
	// and semantic rankings. Score stays the keyword score.
	Semantic map[string]float64
}

// Recall finds past events relevant to free text (a question, a task, or an error message).
//
// Score = term coverage (0-2) + exact error-signature match (3) + current repo (0.5)
// + outcome (worked +0.5, reverted -1) + kind (pattern/decision/fix/dead_end +0.3, task/session +0.2,
// raw error -0.3)
// + recency (up to 0.5, decaying over ~30 days).
func (db *DB) Recall(q string, o RecallOpts) ([]Hit, error) {
	terms := text.Terms(q, 16)
	_, qsig := text.ErrorSignature(q)
	if len(terms) == 0 && qsig == "" && len(o.Semantic) == 0 {
		return nil, nil
	}
	if o.Limit <= 0 {
		o.Limit = db.cfg.RecallLimit
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	var filters []string
	var fargs []any
	if o.Repo != "" {
		filters = append(filters, "repo = ?")
		fargs = append(fargs, o.Repo)
	}
	if o.Days > 0 {
		filters = append(filters, "t >= ?::TIMESTAMP")
		fargs = append(fargs, o.Now.UTC().Add(-time.Duration(o.Days)*24*time.Hour).Format("2006-01-02 15:04:05"))
	}
	if len(o.Kinds) > 0 {
		filters = append(filters, "kind IN (SELECT unnest(string_split(?, chr(31))))")
		fargs = append(fargs, joinUS(o.Kinds))
	}
	if len(o.ExcludeKinds) > 0 {
		filters = append(filters, "kind NOT IN (SELECT unnest(string_split(?, chr(31))))")
		fargs = append(fargs, joinUS(o.ExcludeKinds))
	}
	where := "true"
	if len(filters) > 0 {
		where = strings.Join(filters, " AND ")
	}

	hay := `lower(concat_ws(' ', summary, details, command, array_to_string(tags, ' '), array_to_string(files, ' ')))`
	// Match at the start of a word: "test" matches "tests" but "found" doesn't match "notfound".
	patterns := make([]any, len(terms))
	for i, t := range terms {
		patterns[i] = `(^|[^a-z0-9])` + regexp.QuoteMeta(t)
	}

	// IDF: a term found in most memories ("readme", "github") says little; a rare
	// one ("kubernetes", "sliding") says a lot. Weights come from the same filtered set.
	weights := make([]float64, len(terms))
	rare := make([]bool, len(terms))
	if len(terms) > 0 {
		dfs := make([]string, len(terms))
		for i := range terms {
			dfs[i] = "count(*) FILTER (WHERE regexp_matches(hay, ?))"
		}
		row := db.QueryRow(fmt.Sprintf("SELECT count(*), %s FROM (SELECT %s AS hay FROM events WHERE %s)",
			strings.Join(dfs, ", "), hay, where), append(slices.Clone(patterns), fargs...)...)
		counts := make([]int64, len(terms)+1)
		dest := make([]any, len(counts))
		for i := range counts {
			dest[i] = &counts[i]
		}
		if err := row.Scan(dest...); err != nil {
			return nil, err
		}
		n := float64(counts[0])
		for i := range terms {
			if n < 30 { // too few memories for document frequencies to mean anything
				weights[i] = 1
				rare[i] = true
				continue
			}
			// Terms found nowhere get the highest weight: they still count against
			// the query's coverage, so matching only its generic words scores low.
			weights[i] = math.Max(math.Log((n+1)/(float64(counts[i+1])+0.5)), 0.05)
			rare[i] = counts[i+1] > 0 && weights[i] >= RareIDF
		}
	}
	// Relevance is normalized by the query's strongest terms (up to 5), so long
	// prompts aren't penalized and a match on one generic word scores low.
	sorted := slices.Clone(weights)
	slices.Sort(sorted)
	slices.Reverse(sorted)
	denom := 0.0
	for i := 0; i < len(sorted) && i < 5; i++ {
		denom += sorted[i]
	}
	if denom == 0 {
		denom = 1
	}
	hits, matched, rareMatched := "0", "0", "0"
	var targs []any
	if len(terms) > 0 {
		wparts := make([]string, len(terms))
		cparts := make([]string, len(terms))
		rparts := make([]string, len(terms))
		for i := range terms {
			wparts[i] = fmt.Sprintf("(CASE WHEN regexp_matches(hay, ?) THEN %.4f ELSE 0 END)", weights[i])
			cparts[i] = "(CASE WHEN regexp_matches(hay, ?) THEN 1 ELSE 0 END)"
			r := 0
			if rare[i] {
				r = 1
			}
			rparts[i] = fmt.Sprintf("(CASE WHEN regexp_matches(hay, ?) THEN %d ELSE 0 END)", r)
		}
		hits, matched, rareMatched = strings.Join(wparts, " + "), strings.Join(cparts, " + "), strings.Join(rparts, " + ")
		targs = append(append(slices.Clone(patterns), patterns...), patterns...)
	}

	sem := "SELECT NULL::VARCHAR AS sid, 0.0::DOUBLE AS sim WHERE false"
	if len(o.Semantic) > 0 {
		vals := make([]string, 0, len(o.Semantic))
		for id, v := range o.Semantic {
			vals = append(vals, fmt.Sprintf("(%s, %f)", Lit(id), v))
		}
		sem = "SELECT * FROM (VALUES " + strings.Join(vals, ", ") + ") AS t(sid, sim)"
	}
	sqlText := fmt.Sprintf(`
WITH sem AS (%s), base AS (
  SELECT e.*, coalesce(sem.sim, 0.0) AS sim, %s AS hay FROM events e LEFT JOIN sem ON sem.sid = e.id WHERE %s
), scored AS (
  SELECT *, (%s) AS hits, (%s) AS matched, (%s) AS rare_matched FROM base
)
SELECT %s,
  ( least(hits / %.4f, 1.0) * 2.0
    + CASE WHEN ? <> '' AND error_sig = ? THEN 3 ELSE 0 END
    + CASE WHEN ? <> '' AND repo = ? THEN 0.5 ELSE 0 END
    + CASE outcome WHEN 'worked' THEN 0.5 WHEN 'reverted' THEN -1.0 ELSE 0 END
    + CASE WHEN kind IN ('pattern', 'decision', 'fix', 'dead_end') THEN 0.3 WHEN kind IN ('task', 'session') THEN 0.2
           WHEN kind = 'error' THEN -0.3 ELSE 0 END
    + 0.5 * exp(-greatest(date_diff('second', t, ?::TIMESTAMP), 0) / 86400.0 / 30.0)
  ) AS score, hits::DOUBLE AS evidence, matched::INTEGER AS matched, rare_matched::INTEGER AS rare, sim
FROM scored
WHERE matched > 0 OR (? <> '' AND error_sig = ?) OR sim > 0
ORDER BY (sim > 0) DESC, score DESC, t DESC
LIMIT ?`, sem, hay, where, hits, matched, rareMatched, hitCols, denom)

	args := append(append(fargs, targs...),
		qsig, qsig, o.CurrentRepo, o.CurrentRepo, o.Now.UTC().Format("2006-01-02 15:04:05"),
		qsig, qsig, o.Limit*4+len(o.Semantic))
	rows, err := db.Query(sqlText, args...)
	if err != nil {
		return nil, err
	}
	all, err := scanHits(rows, true)
	if err != nil {
		return nil, err
	}
	if len(o.Semantic) > 0 {
		all = fuse(all)
	}
	// Collapse repeats of the same error so one noisy failure can't fill the results.
	var out []Hit
	seen := map[string]bool{}
	for _, h := range all {
		if h.Kind == store.KindError && h.ErrorSig != "" {
			key := h.ErrorSig
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		out = append(out, h)
		if len(out) >= o.Limit {
			break
		}
	}
	return out, nil
}

// fuse orders hits by reciprocal rank fusion of the keyword ranking (Score,
// for hits that matched words or an error signature) and the semantic ranking
// (Similarity). Neither scale has to be calibrated against the other.
func fuse(hits []Hit) []Hit {
	const k = 60.0
	fused := make(map[string]float64, len(hits))
	byScore := slices.Clone(hits)
	slices.SortStableFunc(byScore, func(a, b Hit) int { return cmpDesc(a.Score, b.Score) })
	r := 0
	for _, h := range byScore {
		if h.Matched > 0 || h.Evidence > 0 || h.ErrorSig != "" && h.Score >= 3 {
			r++
			fused[h.ID] += 1 / (k + float64(r))
		}
	}
	bySim := slices.Clone(hits)
	slices.SortStableFunc(bySim, func(a, b Hit) int { return cmpDesc(a.Similarity, b.Similarity) })
	r = 0
	for _, h := range bySim {
		if h.Similarity > 0 {
			r++
			fused[h.ID] += 1 / (k + float64(r))
		}
	}
	out := slices.Clone(hits)
	slices.SortStableFunc(out, func(a, b Hit) int {
		if c := cmpDesc(fused[a.ID], fused[b.ID]); c != 0 {
			return c
		}
		return cmpDesc(a.Score, b.Score)
	})
	return out
}

func cmpDesc(a, b float64) int {
	switch {
	case a > b:
		return -1
	case a < b:
		return 1
	}
	return 0
}

// Recent lists the latest notable events (raw errors excluded unless kinds asks for them).
func (db *DB) Recent(repo string, kinds []string, limit int) ([]Hit, error) {
	if limit <= 0 {
		limit = 10
	}
	where := "kind <> 'error'"
	var args []any
	if len(kinds) > 0 {
		where = "kind IN (SELECT unnest(string_split(?, chr(31))))"
		args = append(args, joinUS(kinds))
	}
	if repo != "" {
		where += " AND repo = ?"
		args = append(args, repo)
	}
	args = append(args, limit)
	rows, err := db.Query(fmt.Sprintf("SELECT %s FROM events WHERE %s ORDER BY t DESC LIMIT ?", hitCols, where), args...)
	if err != nil {
		return nil, err
	}
	return scanHits(rows, false)
}

// Get returns a single event by id.
func (db *DB) Get(id string) (*Hit, error) {
	rows, err := db.Query(fmt.Sprintf("SELECT %s FROM events WHERE id = ?", hitCols), id)
	if err != nil {
		return nil, err
	}
	hits, err := scanHits(rows, false)
	if err != nil || len(hits) == 0 {
		return nil, err
	}
	return &hits[0], nil
}

// joinUS joins values with the ASCII unit separator, split again in SQL with string_split(?, chr(31)).
func joinUS(ss []string) string { return strings.Join(ss, "\x1f") }
