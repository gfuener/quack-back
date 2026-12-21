// Package forget removes data from quackback's own store.
//
// Two modes:
//
//   - Sessions: delete everything stored from one or more sessions (memories,
//     transcript records, import state) and mark them forgotten, so later syncs
//     and hooks never store them again.
//   - Text: replace every occurrence of a string (a leaked token, a name) with
//     [forgotten] wherever it is stored.
//
// Both rewrite raw JSONL, archive Parquet and state files in place (temp file +
// rename). Only quackback's copy changes: the agents' own transcripts are left alone.
package forget

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gfuener/quack-back/internal/compact"
	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/store"
)

// Placeholder replaces forgotten text.
const Placeholder = "[forgotten]"

// MinTextLen guards against wiping common words by accident.
const MinTextLen = 6

// Result counts what was (or, in a dry run, would be) changed.
type Result struct {
	Events      int      `json:"events"`             // memory rows removed or changed
	Transcripts int      `json:"transcript_records"` // transcript rows removed or changed
	StateFiles  int      `json:"state_files"`
	Embeddings  int      `json:"embeddings,omitempty"` // semantic search vectors removed
	Files       []string `json:"files,omitempty"`      // files rewritten or removed
}

func (r *Result) Total() int { return r.Events + r.Transcripts + r.StateFiles }

// change decides what to do with one stored record (a JSON object).
type change struct {
	drop      func(m map[string]any) bool // delete the record
	edit      func(m map[string]any) bool // modify in place; reports whether it changed
	hint      func(line []byte) bool      // cheap pre-filter: could this line be affected?
	sqlWhere  func(cols []col) string     // Parquet: rows affected
	sqlSelect func(cols []col) string     // Parquet: replacement SELECT list ("" = drop matching rows)
}

type col struct{ name, typ string }

// Sessions forgets whole sessions by id.
func Sessions(cfg *config.Config, ids []string, dryRun bool) (*Result, error) {
	if len(ids) == 0 {
		return &Result{}, nil
	}
	set := map[string]bool{}
	for _, id := range ids {
		set[id] = true
	}
	if !dryRun {
		// Mark first, so a sync running right now stops storing these sessions.
		for _, id := range ids {
			if err := store.MarkForgotten(cfg, id); err != nil {
				return nil, err
			}
		}
	}
	lits := make([]string, 0, len(ids))
	for _, id := range ids {
		lits = append(lits, query.Lit(id))
	}
	ch := change{
		drop: func(m map[string]any) bool { s, _ := m["session_id"].(string); return set[s] },
		hint: func(line []byte) bool {
			for _, id := range ids {
				if bytes.Contains(line, []byte(id)) {
					return true
				}
			}
			return false
		},
		sqlWhere: func([]col) string { return "session_id IN (" + strings.Join(lits, ", ") + ")" },
	}
	res, err := apply(cfg, ch, dryRun)
	if err != nil {
		return nil, err
	}
	// Semantic search vectors of these sessions' memories.
	vecs, _ := filepath.Glob(filepath.Join(cfg.EmbeddingsDir(), "*", "*.jsonl"))
	for _, f := range vecs {
		n, err := rewriteFile(f, true, ch, dryRun)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			res.Embeddings += n
			res.Files = append(res.Files, f)
		}
	}
	// Import state holds prompts and replies too.
	for _, id := range ids {
		name := unsafeName(id) + ".json"
		matches, _ := filepath.Glob(filepath.Join(cfg.Home, "state", "*", name))
		for _, m := range matches {
			res.StateFiles++
			res.Files = append(res.Files, m)
			if !dryRun {
				if err := os.Remove(m); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
			}
		}
	}
	return res, nil
}

// Text replaces every stored occurrence of s with Placeholder.
func Text(cfg *config.Config, s string, dryRun bool) (*Result, error) {
	if len(strings.TrimSpace(s)) < MinTextLen {
		return nil, fmt.Errorf("text to forget must be at least %d characters", MinTextLen)
	}
	esc, _ := json.Marshal(s) // how it looks inside a JSON line
	escaped := esc[1 : len(esc)-1]
	lit := query.Lit(s)
	ch := change{
		edit: func(m map[string]any) bool { return scrub(m, s) },
		hint: func(line []byte) bool {
			return bytes.Contains(line, []byte(s)) || bytes.Contains(line, escaped)
		},
		sqlWhere: func(cols []col) string {
			var or []string
			for _, c := range cols {
				switch c.typ {
				case "VARCHAR":
					or = append(or, fmt.Sprintf("coalesce(contains(%s, %s), false)", c.name, lit))
				case "VARCHAR[]":
					or = append(or, fmt.Sprintf("coalesce(len(list_filter(%s, lambda x: contains(x, %s))) > 0, false)", c.name, lit))
				}
			}
			if len(or) == 0 {
				return "false"
			}
			return strings.Join(or, " OR ")
		},
		sqlSelect: func(cols []col) string {
			sel := make([]string, len(cols))
			for i, c := range cols {
				switch c.typ {
				case "VARCHAR":
					sel[i] = fmt.Sprintf("replace(%s, %s, %s) AS %s", c.name, lit, query.Lit(Placeholder), c.name)
				case "VARCHAR[]":
					sel[i] = fmt.Sprintf("list_transform(%s, lambda x: replace(x, %s, %s)) AS %s", c.name, lit, query.Lit(Placeholder), c.name)
				default:
					sel[i] = c.name
				}
			}
			return strings.Join(sel, ", ")
		},
	}
	res, err := apply(cfg, ch, dryRun)
	if err != nil {
		return nil, err
	}
	states, _ := filepath.Glob(filepath.Join(cfg.Home, "state", "*", "*.json"))
	for _, f := range states {
		n, err := rewriteFile(f, false, ch, dryRun)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			res.StateFiles++
			res.Files = append(res.Files, f)
		}
	}
	return res, nil
}

// apply runs a change over both datasets, raw and archived.
func apply(cfg *config.Config, ch change, dryRun bool) (*Result, error) {
	unlock, err := compact.Lock(cfg) // archives must not be rewritten underneath us
	if err != nil {
		return nil, fmt.Errorf("%w; try again in a minute", err)
	}
	defer unlock()

	res := &Result{}
	for _, ds := range []query.Dataset{query.Events, query.Transcripts} {
		count := &res.Events
		if ds.Name == query.Transcripts.Name {
			count = &res.Transcripts
		}
		for _, f := range ds.RawFiles(cfg) {
			n, err := rewriteFile(f, true, ch, dryRun)
			if err != nil {
				return nil, err
			}
			if n > 0 {
				*count += n
				res.Files = append(res.Files, f)
			}
		}
		for _, f := range ds.ArchiveFiles(cfg) {
			n, err := rewriteParquet(f, ch, dryRun)
			if err != nil {
				return nil, err
			}
			if n > 0 {
				*count += n
				res.Files = append(res.Files, f)
			}
		}
	}
	return res, nil
}

// rewriteFile applies a change to a JSONL file (jsonl=true) or a single JSON
// document. It returns how many records were dropped or changed. Agents may be
// appending to the file meanwhile: if it grows while we work, start over.
func rewriteFile(path string, jsonl bool, ch change, dryRun bool) (int, error) {
	for attempt := 0; attempt < 5; attempt++ {
		data, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return 0, nil
			}
			return 0, err
		}
		var chunks [][]byte
		if jsonl {
			chunks = bytes.SplitAfter(data, []byte("\n"))
		} else {
			chunks = [][]byte{data}
		}
		var out bytes.Buffer
		n := 0
		for _, c := range chunks {
			body := bytes.TrimRight(c, "\n")
			if len(body) == 0 || !ch.hint(body) {
				out.Write(c)
				continue
			}
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.UseNumber()
			var m map[string]any
			if dec.Decode(&m) != nil {
				out.Write(c) // a half-written line: leave it to its writer
				continue
			}
			if ch.drop != nil && ch.drop(m) {
				n++
				continue
			}
			if ch.edit != nil && ch.edit(m) {
				n++
				b, err := json.Marshal(m)
				if err != nil {
					return 0, err
				}
				out.Write(b)
				if bytes.HasSuffix(c, []byte("\n")) {
					out.WriteByte('\n')
				}
				continue
			}
			out.Write(c)
		}
		if n == 0 || dryRun {
			return n, nil
		}
		tmp := path + ".forget.tmp"
		if err := os.WriteFile(tmp, out.Bytes(), 0o600); err != nil {
			return 0, err
		}
		if st, err := os.Stat(path); err != nil || st.Size() != int64(len(data)) {
			os.Remove(tmp)
			continue // the file changed while we read it: redo with the new content
		}
		if out.Len() == 0 {
			os.Remove(tmp)
			return n, os.Remove(path)
		}
		return n, os.Rename(tmp, path)
	}
	return 0, fmt.Errorf("%s kept changing; run forget again", path)
}

func rewriteParquet(path string, ch change, dryRun bool) (int, error) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	src := fmt.Sprintf("read_parquet(%s)", query.Lit(path))
	rows, err := db.Query("SELECT column_name, column_type FROM (DESCRIBE SELECT * FROM " + src + ")")
	if err != nil {
		return 0, err
	}
	var cols []col
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.name, &c.typ); err != nil {
			rows.Close()
			return 0, err
		}
		cols = append(cols, c)
	}
	rows.Close()
	if !hasCol(cols, "session_id") && ch.drop != nil {
		return 0, nil
	}
	where := ch.sqlWhere(cols)
	var n int
	if err := db.QueryRow(fmt.Sprintf("SELECT count(*) FROM %s WHERE %s", src, where)).Scan(&n); err != nil {
		return 0, err
	}
	if n == 0 || dryRun {
		return n, nil
	}
	var sel string
	if ch.sqlSelect != nil {
		sel = fmt.Sprintf("SELECT %s FROM %s", ch.sqlSelect(cols), src)
	} else {
		sel = fmt.Sprintf("SELECT * FROM %s WHERE NOT (%s)", src, where)
	}
	tmp := path + ".forget.tmp"
	if _, err := db.Exec(fmt.Sprintf("COPY (%s ORDER BY ts) TO %s (FORMAT parquet, COMPRESSION zstd)", sel, query.Lit(tmp))); err != nil {
		os.Remove(tmp)
		return 0, err
	}
	_ = os.Chmod(tmp, 0o600)
	return n, os.Rename(tmp, path)
}

func hasCol(cols []col, name string) bool {
	for _, c := range cols {
		if c.name == name {
			return true
		}
	}
	return false
}

// scrub replaces s in every string inside v (maps and lists included).
func scrub(v any, s string) bool {
	changed := false
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if str, ok := x.(string); ok {
				if strings.Contains(str, s) {
					t[k] = strings.ReplaceAll(str, s, Placeholder)
					changed = true
				}
			} else if scrub(x, s) {
				changed = true
			}
		}
	case []any:
		for i, x := range t {
			if str, ok := x.(string); ok {
				if strings.Contains(str, s) {
					t[i] = strings.ReplaceAll(str, s, Placeholder)
					changed = true
				}
			} else if scrub(x, s) {
				changed = true
			}
		}
	}
	return changed
}

func unsafeName(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-') {
			b[i] = '_'
		}
	}
	return string(b)
}
