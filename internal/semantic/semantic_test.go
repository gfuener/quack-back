package semantic

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/forget"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/store"
)

// fakeEmbedder maps words to "concepts", so texts about the same thing in
// different words get similar vectors, like a real embedding model.
type fakeEmbedder struct{ calls int }

var concepts = map[string]int{
	"admob": 0, "ads": 0, "ad": 0, "app-ads.txt": 0, "network": 0,
	"verify": 1, "verified": 1, "unverified": 1, "verification": 1,
	"website": 2, "site": 2, "domain": 2, "file": 2,
	"rate": 3, "limit": 3, "limiting": 3, "throttle": 3,
	"redis": 4, "pods": 4, "cluster": 4,
}

func (f *fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	f.calls += len(texts)
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, 6)
		for _, w := range strings.Fields(strings.ToLower(t)) {
			if c, ok := concepts[strings.Trim(w, ".,?!:;'\"")]; ok {
				v[c]++
			} else {
				v[5] += 0.1 // everything else: a little shared noise
			}
		}
		var n float64
		for _, x := range v {
			n += float64(x * x)
		}
		for j := range v {
			v[j] /= float32(math.Sqrt(n))
		}
		out[i] = v
	}
	return out, nil
}

func setup(t *testing.T) (*config.Config, *Engine, *fakeEmbedder) {
	t.Helper()
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Search.Semantic = true
	fake := &fakeEmbedder{}
	return cfg, NewWith(cfg, "fake/model", fake), fake
}

func add(t *testing.T, cfg *config.Config, id, session, summary string) {
	t.Helper()
	if _, err := store.Append(cfg, store.Input{ID: id, Kind: store.KindTurn, Summary: summary, SessionID: session, Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
}

func syncNow(t *testing.T, cfg *config.Config, eng *Engine) int {
	t.Helper()
	db, err := query.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n, err := eng.Sync(context.Background(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSyncIsIncremental(t *testing.T) {
	cfg, eng, fake := setup(t)
	add(t, cfg, "turn-ads", "s1", "AdMob says app-ads.txt is unverified on the domain")
	add(t, cfg, "turn-rate", "s2", "Add rate limiting with redis across pods")
	if _, err := store.Append(cfg, store.Input{Kind: store.KindError, Summary: "boom", ErrorText: "boom", SessionID: "s2"}); err != nil {
		t.Fatal(err)
	}
	if n := syncNow(t, cfg, eng); n != 2 {
		t.Fatalf("first sync embedded %d, want 2 (errors are skipped)", n)
	}
	if n := syncNow(t, cfg, eng); n != 0 || fake.calls != 2 {
		t.Fatalf("second sync should embed nothing: n=%d calls=%d", n, fake.calls)
	}
	add(t, cfg, "turn-rate", "s2", "Add rate limiting with redis across pods; Retry-After headers done") // same id, new text
	if n := syncNow(t, cfg, eng); n != 1 {
		t.Fatalf("a changed memory should be re-embedded once, got %d", n)
	}
	if eng.Count() != 2 {
		t.Fatalf("count = %d", eng.Count())
	}
}

func TestSearchFindsMeaningWithoutSharedWords(t *testing.T) {
	cfg, eng, _ := setup(t)
	add(t, cfg, "turn-ads", "s1", "AdMob says app-ads.txt is unverified on the domain")
	add(t, cfg, "turn-rate", "s2", "Add rate limiting with redis across pods")
	for i := 0; i < 5; i++ {
		add(t, cfg, "turn-x"+string(rune('a'+i)), "s3", "polish the onboarding screens and colors")
	}
	syncNow(t, cfg, eng)

	q := "my ad network can't verify the file on my website"
	m, err := eng.Search(context.Background(), q, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m["turn-ads"]; !ok {
		t.Fatalf("semantic search missed the AdMob memory: %v", m)
	}

	db, err := query.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	kw, _ := db.Recall(q, query.RecallOpts{Limit: 3})
	for _, h := range kw {
		if h.ID == "turn-ads" {
			t.Fatal("test premise: keyword recall should not find it (no shared words)")
		}
	}
	hits, err := db.Recall(q, query.RecallOpts{Limit: 3, Semantic: m})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].ID != "turn-ads" || hits[0].Similarity <= 0 {
		t.Fatalf("hybrid recall should rank the AdMob memory first: %+v", hits)
	}
	// Filters still apply to semantic candidates.
	if hits, _ := db.Recall(q, query.RecallOpts{Limit: 3, Semantic: m, Kinds: []string{"pattern"}}); len(hits) != 0 {
		t.Fatalf("kind filter ignored: %+v", hits)
	}
}

func TestSearchBeforeEmbeddingLoadsNothing(t *testing.T) {
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	loaded := false
	eng := &Engine{cfg: cfg, model: "fake/model", load: func() (Embedder, error) { loaded = true; return &fakeEmbedder{}, nil }}
	if m, err := eng.Search(context.Background(), "anything", 5); err != nil || m != nil || loaded {
		t.Fatalf("no vectors yet: want no results and no model load (m=%v err=%v loaded=%v)", m, err, loaded)
	}
}

func TestForgottenAndPrunedMemoriesLoseTheirVectors(t *testing.T) {
	cfg, eng, _ := setup(t)
	add(t, cfg, "turn-ads", "s1", "AdMob says app-ads.txt is unverified")
	add(t, cfg, "turn-rate", "s2", "rate limiting with redis")
	syncNow(t, cfg, eng)

	if _, err := forget.Sessions(cfg, []string{"s1"}, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(cfg.EmbeddingsDir(), "fake_model", "vectors.jsonl"))
	if strings.Contains(string(b), "turn-ads") {
		t.Fatal("forget should remove the session's vectors")
	}
	if eng.Count() != 1 {
		t.Fatalf("count = %d", eng.Count())
	}
}

func TestBusyLock(t *testing.T) {
	cfg, eng, _ := setup(t)
	unlock, err := eng.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	db, _ := query.Open(cfg)
	defer db.Close()
	if _, err := eng.Sync(context.Background(), db, nil); err != ErrBusy {
		t.Fatalf("want ErrBusy, got %v", err)
	}
}

func TestVectorRoundTrip(t *testing.T) {
	v := []float32{0.5, -1.25, 3e-7, 0}
	got, err := decode(encode(v))
	if err != nil || len(got) != len(v) {
		t.Fatal(err)
	}
	for i := range v {
		if got[i] != v[i] {
			t.Fatalf("%v != %v", got, v)
		}
	}
}
