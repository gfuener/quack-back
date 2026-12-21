// Package semantic adds meaning-based search over memories, fully local.
//
// Memories are embedded with a small text-embedding model (rembed, pure Go: no
// cgo, no ONNX Runtime). The model is downloaded once from Hugging Face into
// ~/.quackback/models; nothing else ever leaves the machine.
//
// Vectors live next to the other data, append-only:
//
//	~/.quackback/embeddings/<model>/vectors.jsonl   {"id", "session_id", "h", "v"}
//
// "h" is a hash of the embedded text, so a memory is re-embedded only when it
// changes (session summaries grow as sessions go on); the latest line per id
// wins. Search embeds the query and scans all vectors: at personal scale (tens
// of thousands of memories) that takes milliseconds, so no index is needed.
package semantic

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/rostamlabs/rembed"

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/query"
)

// Embedder turns texts into L2-normalized vectors.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Engine embeds with the configured model, loaded on first use and kept.
type Engine struct {
	cfg   *config.Config
	model string
	load  func() (Embedder, error)
	once  sync.Once
	emb   Embedder
	err   error
}

// New returns an engine for cfg's model. Nothing is loaded or downloaded yet.
func New(cfg *config.Config) *Engine {
	model := cfg.Search.Model
	if model == "" {
		model = config.DefaultModel
	}
	e := &Engine{cfg: cfg, model: model}
	e.load = func() (Embedder, error) {
		if err := os.MkdirAll(cfg.ModelsDir(), 0o700); err != nil {
			return nil, err
		}
		os.Setenv("REMBED_CACHE", cfg.ModelsDir()) // rembed reads its cache dir from here
		return rembed.Load(model)
	}
	return e
}

// NewWith returns an engine using a given embedder (tests).
func NewWith(cfg *config.Config, model string, emb Embedder) *Engine {
	return &Engine{cfg: cfg, model: model, load: func() (Embedder, error) { return emb, nil }}
}

// Model is the engine's model name.
func (e *Engine) Model() string { return e.model }

func (e *Engine) embedder() (Embedder, error) {
	e.once.Do(func() { e.emb, e.err = e.load() })
	return e.emb, e.err
}

var slugRe = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

func (e *Engine) dir() string {
	return filepath.Join(e.cfg.EmbeddingsDir(), slugRe.ReplaceAllString(e.model, "_"))
}
func (e *Engine) file() string { return filepath.Join(e.dir(), "vectors.jsonl") }

type record struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id,omitempty"`
	Hash      string `json:"h"`
	Vec       string `json:"v"` // base64 little-endian float32
}

type entry struct {
	hash string
	vec  []float32
}

// load reads the vectors (latest per id) and how many lines the file has.
func (e *Engine) loadIndex() (map[string]entry, int, error) {
	idx := map[string]entry{}
	f, err := os.Open(e.file())
	if errors.Is(err, os.ErrNotExist) {
		return idx, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	lines := 0
	for sc.Scan() {
		var r record
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue // a half-written line
		}
		v, err := decode(r.Vec)
		if err != nil {
			continue
		}
		lines++
		idx[r.ID] = entry{r.Hash, v}
	}
	return idx, lines, sc.Err()
}

// Count reports how many memories have vectors.
func (e *Engine) Count() int {
	idx, _, _ := e.loadIndex()
	return len(idx)
}

// Search returns the k memories closest in meaning to q, as id -> similarity.
// It returns nothing (and loads no model) until memories have been embedded.
func (e *Engine) Search(ctx context.Context, q string, k int) (map[string]float64, error) {
	idx, _, err := e.loadIndex()
	if err != nil || len(idx) == 0 {
		return nil, err
	}
	emb, err := e.embedder()
	if err != nil {
		return nil, err
	}
	qv, err := emb.Embed(ctx, []string{q})
	if err != nil {
		return nil, err
	}
	type hit struct {
		id  string
		sim float64
	}
	hits := make([]hit, 0, len(idx))
	for id, en := range idx {
		if len(en.vec) == len(qv[0]) {
			hits = append(hits, hit{id, dot(en.vec, qv[0])})
		}
	}
	slices.SortFunc(hits, func(a, b hit) int {
		if a.sim > b.sim {
			return -1
		} else if a.sim < b.sim {
			return 1
		}
		return 0
	})
	out := map[string]float64{}
	for _, h := range hits[:min(k, len(hits))] {
		out[h.id] = math.Round(h.sim*1000) / 1000
	}
	return out, nil
}

// Candidates is how many nearest memories a search contributes to recall.
const Candidates = 30

// ErrBusy means another process is embedding right now.
var ErrBusy = errors.New("another quackback process is embedding memories")

// maxText bounds what is embedded per memory; the models read ~512 tokens anyway.
const maxText = 2000

// Sync embeds memories that have no vector yet, or whose text changed, and
// drops vectors of memories that no longer exist. progress (optional) is
// called after each batch. It returns how many memories were embedded.
func (e *Engine) Sync(ctx context.Context, db *query.DB, progress func(done, total int)) (int, error) {
	unlock, err := e.lock()
	if err != nil {
		return 0, err
	}
	defer unlock()

	idx, lines, err := e.loadIndex()
	if err != nil {
		return 0, err
	}
	rows, err := db.QueryContext(ctx, `SELECT id, coalesce(session_id, ''), left(concat_ws(' ', summary, details), ?)
		FROM events WHERE kind <> 'error' ORDER BY t`, maxText)
	if err != nil {
		return 0, err
	}
	type todo struct{ id, session, text, hash string }
	var work []todo
	live := map[string]bool{}
	for rows.Next() {
		var t todo
		if err := rows.Scan(&t.id, &t.session, &t.text); err != nil {
			rows.Close()
			return 0, err
		}
		live[t.id] = true
		sum := sha256.Sum256([]byte(e.model + "\x00" + t.text))
		t.hash = hex.EncodeToString(sum[:8])
		if idx[t.id].hash != t.hash {
			work = append(work, t)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	if len(work) > 0 {
		emb, err := e.embedder()
		if err != nil {
			return 0, fmt.Errorf("loading embedding model %s: %w", e.model, err)
		}
		if err := os.MkdirAll(e.dir(), 0o700); err != nil {
			return 0, err
		}
		f, err := os.OpenFile(e.file(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		const batch = 32
		for i := 0; i < len(work); i += batch {
			if err := ctx.Err(); err != nil {
				return i, err
			}
			part := work[i:min(i+batch, len(work))]
			texts := make([]string, len(part))
			for j, t := range part {
				texts[j] = t.text
			}
			vecs, err := emb.Embed(ctx, texts)
			if err != nil {
				return i, err
			}
			var buf []byte
			for j, t := range part {
				b, _ := json.Marshal(record{ID: t.id, SessionID: t.session, Hash: t.hash, Vec: encode(vecs[j])})
				buf = append(append(buf, b...), '\n')
				idx[t.id] = entry{t.hash, vecs[j]}
				lines++
			}
			if _, err := f.Write(buf); err != nil {
				return i, err
			}
			if progress != nil {
				progress(min(i+batch, len(work)), len(work))
			}
		}
	}

	// Rewrite the file when it is mostly superseded lines or vectors of
	// memories that are gone (pruned by retention, or forgotten).
	liveCount := 0
	for id := range idx {
		if live[id] {
			liveCount++
		}
	}
	if lines > 2*liveCount+100 || liveCount < len(idx) {
		if err := e.rewrite(idx, live); err != nil {
			return len(work), err
		}
	}
	return len(work), nil
}

func (e *Engine) rewrite(idx map[string]entry, live map[string]bool) error {
	ids := make([]string, 0, len(idx))
	for id := range idx {
		if live[id] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	// Session ids for the rewritten lines come from the current file.
	sessions := map[string]string{}
	if f, err := os.Open(e.file()); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), 4<<20)
		for sc.Scan() {
			var r record
			if json.Unmarshal(sc.Bytes(), &r) == nil {
				sessions[r.ID] = r.SessionID
			}
		}
		f.Close()
	}
	var buf []byte
	for _, id := range ids {
		b, _ := json.Marshal(record{ID: id, SessionID: sessions[id], Hash: idx[id].hash, Vec: encode(idx[id].vec)})
		buf = append(append(buf, b...), '\n')
	}
	tmp := e.file() + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, e.file())
}

func (e *Engine) lock() (func(), error) {
	if err := os.MkdirAll(e.cfg.Home, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(e.cfg.Home, ".embed.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		if st, serr := os.Stat(path); serr == nil && time.Since(st.ModTime()) > time.Hour {
			_ = os.Remove(path) // left by a crashed run
			f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		}
	}
	if err != nil {
		return nil, ErrBusy
	}
	fmt.Fprintf(f, "%d\n", os.Getpid())
	f.Close()
	return func() { _ = os.Remove(path) }, nil
}

func dot(a, b []float32) float64 {
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

func encode(v []float32) string {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return base64.StdEncoding.EncodeToString(b)
}

func decode(s string) ([]float32, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b)%4 != 0 {
		return nil, fmt.Errorf("bad vector")
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v, nil
}
