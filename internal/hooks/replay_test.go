package hooks

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/query"
)

// TestReplayPrompts replays real prompts from your own store through the
// suggestion logic and writes what each would get, to tune it on real data.
// It only reads. Run it with:
//
//	QUACKBACK_REPLAY=out.tsv go test ./internal/hooks -run TestReplayPrompts -v
func TestReplayPrompts(t *testing.T) {
	out := os.Getenv("QUACKBACK_REPLAY")
	if out == "" {
		t.Skip("set QUACKBACK_REPLAY=<output.tsv> to replay prompts from your store")
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	db, err := query.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT any_value(session_id), any_value(coalesce(repo, '')), text FROM transcripts
		WHERE role = 'user' AND t > now() - INTERVAL 42 DAY AND length(text) BETWEEN 20 AND 3000
		  AND NOT starts_with(ltrim(text), '<') GROUP BY text ORDER BY max(t)`)
	if err != nil {
		t.Fatal(err)
	}
	type prompt struct{ session, repo, text string }
	var prompts []prompt
	for rows.Next() {
		var p prompt
		if err := rows.Scan(&p.session, &p.repo, &p.text); err != nil {
			t.Fatal(err)
		}
		prompts = append(prompts, p)
	}
	rows.Close()

	var b strings.Builder
	b.WriteString("suggested\tprompt_repo\thit_repo\tscore\tevidence\tmatched\trare\tprompt\thit\n")
	n := 0
	for _, p := range prompts {
		hits, err := PromptContext(cfg, db, p.text, p.session, p.repo)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) == 0 {
			fmt.Fprintf(&b, "0\t%s\t\t\t\t\t\t%s\t\n", p.repo, oneLine(p.text, 120))
			continue
		}
		n++
		for _, h := range hits {
			fmt.Fprintf(&b, "1\t%s\t%s\t%.2f\t%.1f\t%d\t%d\t%s\t%s\n", p.repo, h.Repo, h.Score, h.Evidence, h.Matched, h.Rare, oneLine(p.text, 120), oneLine(h.Summary, 90))
		}
	}
	if err := os.WriteFile(out, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d prompts, %d would get suggestions (%.0f%%); details in %s", len(prompts), n, 100*float64(n)/float64(max(len(prompts), 1)), out)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}
