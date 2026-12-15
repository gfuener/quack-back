package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/forget"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/text"
)

func cmdForget(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("forget", flag.ContinueOnError)
	txt := fs.String("text", "", "replace this exact string everywhere it is stored")
	stdin := fs.Bool("stdin", false, "read the string to forget from stdin (keeps it out of shell history)")
	dry := fs.Bool("dry-run", false, "show what would change, change nothing")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if *stdin {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			return err
		}
		*txt = strings.TrimRight(string(b), "\r\n")
	}
	switch {
	case *txt != "" && len(pos) > 0:
		return errors.New("give session refs or --text, not both")
	case *txt != "":
		return forgetText(cfg, *txt, *dry, *yes)
	case len(pos) > 0:
		return forgetSessions(cfg, pos, *dry, *yes)
	}
	return errors.New("usage: quackback forget <session-ref...> | --text S | --stdin   [--dry-run] [--yes]")
}

func forgetSessions(cfg *config.Config, refs []string, dry, yes bool) error {
	db, err := openSynced(cfg)
	if err != nil {
		return err
	}
	var ids []string
	for _, ref := range refs {
		id, err := resolveForget(db, ref)
		if err != nil {
			db.Close()
			return err
		}
		ids = append(ids, id)
		var agent, repo, title, ts string
		if db.QueryRow(`SELECT coalesce(agent,''), coalesce(repo,''), coalesce(summary,''), coalesce(ts,'')
			FROM events WHERE id = ?`, "sess-"+id).Scan(&agent, &repo, &title, &ts) != nil {
			_ = db.QueryRow(`SELECT coalesce(any_value(agent),''), coalesce(any_value(repo),''), '', coalesce(max(ts),'')
				FROM transcripts WHERE session_id = ?`, id).Scan(&agent, &repo, &title, &ts)
		}
		fmt.Printf("%s · %s · %s · last active %s\n", id, agent, repo, short(ts))
		if title != "" {
			fmt.Printf("  %s\n", text.FirstLine(title, 120))
		}
	}
	db.Close()

	plan, err := forget.Sessions(cfg, ids, true)
	if err != nil {
		return err
	}
	fmt.Printf("\nWould delete %d memories, %d transcript records and %d state files from %s.\n",
		plan.Events, plan.Transcripts, plan.StateFiles, cfg.Home)
	fmt.Println("These sessions will not be captured again, even if they continue.")
	if dry {
		return nil
	}
	if !confirm(yes) {
		return errors.New("nothing changed")
	}
	res, err := forget.Sessions(cfg, ids, false)
	if err != nil {
		return err
	}
	fmt.Printf("Forgot %d session(s): %d memories, %d transcript records, %d state files.\n",
		len(ids), res.Events, res.Transcripts, res.StateFiles)
	fmt.Println("Note: only quackback's copy is gone. The agent's own transcript (e.g. ~/.claude/projects) is untouched.")
	return nil
}

func forgetText(cfg *config.Config, s string, dry, yes bool) error {
	plan, err := forget.Text(cfg, s, true)
	if err != nil {
		return err
	}
	if plan.Total() == 0 {
		fmt.Println("Not found in quackback's store.")
		return nil
	}
	fmt.Printf("Found in %d memories, %d transcript records and %d state files (%d files).\n",
		plan.Events, plan.Transcripts, plan.StateFiles, len(plan.Files))
	fmt.Printf("Each occurrence will be replaced with %s.\n", forget.Placeholder)
	if dry {
		return nil
	}
	if !confirm(yes) {
		return errors.New("nothing changed")
	}
	res, err := forget.Text(cfg, s, false)
	if err != nil {
		return err
	}
	fmt.Printf("Replaced it in %d memories, %d transcript records and %d state files.\n", res.Events, res.Transcripts, res.StateFiles)
	fmt.Println("Note: the agents' own transcripts still contain it, and if it is a secret, rotate it.")
	fmt.Println("To keep it out of future captures, add a pattern for it to redact_patterns in config.toml.")
	return nil
}

// resolveForget maps a ref to a session id, also for sessions that only have memories.
func resolveForget(db *query.DB, ref string) (string, error) {
	if id, _, err := db.ResolveSession(ref); err == nil {
		return id, nil
	}
	prefix := strings.TrimPrefix(strings.TrimSpace(ref), "sess-")
	rows, err := db.Query(`SELECT DISTINCT session_id FROM events WHERE session_id IS NOT NULL
		AND (starts_with(session_id, ?) OR id = ?) LIMIT 2`, prefix, ref)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("no session matches %q", ref)
	case 1:
		return ids[0], nil
	}
	return "", fmt.Errorf("%q matches more than one session; use more of the id", ref)
}

func confirm(yes bool) bool {
	if yes {
		return true
	}
	if st, err := os.Stdin.Stat(); err != nil || st.Mode()&os.ModeCharDevice == 0 {
		fmt.Fprintln(os.Stderr, "Not a terminal: pass --yes to confirm.")
		return false
	}
	fmt.Print("Forget it? This can't be undone. [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes"
}

func short(ts string) string {
	if len(ts) >= 16 {
		return strings.Replace(ts[:16], "T", " ", 1)
	}
	return ts
}
