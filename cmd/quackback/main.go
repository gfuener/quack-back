// Command quackback is rolling-window work memory for coding agents.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/gfuener/quack-back/internal/capture"
	"github.com/gfuener/quack-back/internal/compact"
	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/format"
	"github.com/gfuener/quack-back/internal/gitinfo"
	"github.com/gfuener/quack-back/internal/hooks"
	"github.com/gfuener/quack-back/internal/mcpserver"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/semantic"
	"github.com/gfuener/quack-back/internal/setup"
	"github.com/gfuener/quack-back/internal/store"
)

// version is set at build time with -ldflags "-X main.version=..."
var version = "dev"

const usage = `quackback — work memory for coding agents, across sessions, repos and agents

Setup:
  quackback init                                      detect agents, connect them, import history
  quackback setup <claude|opencode|codex> [--write]   connect one agent (prints changes without --write)

Find past work:
  quackback recall <query...>   [--this-repo] [--repo R] [--days N] [--kinds a,b] [--limit N] [--json]
  quackback search <query...>   [--this-repo] [--agent A] [--days N] [--limit N] [--json]   full-text, transcripts
  quackback sessions            [--this-repo] [--agent A] [--hours N] [--limit N] [--json]   active / recent sessions
  quackback session <ref>       [--tail] [--offset N] [--max-chars N]   full transcript (sess-.., turn-.., id)
  quackback recent              [--this-repo] [--kinds a,b] [--limit N] [--json]
  quackback insights            [--this-repo] [--days N] [--json]   where you worked, themes, recurring trouble
  quackback embed               [--quiet]   make memories searchable by meaning (needs [search] semantic = true)
  quackback sql "<SELECT ... FROM events | transcripts ...>"

Record:
  quackback record <kind> <summary> [--details D] [--error-text E | --error-file F|-]
                   [--command C] [--files a,b] [--tags a,b] [--outcome O]
  quackback outcome <id> <worked|partial|reverted|unknown> [--note N]

Forget:
  quackback forget <session-ref...>  [--dry-run] [--yes]   delete sessions from quackback's store, for good
  quackback forget --text S | --stdin [--dry-run] [--yes]  replace a string (e.g. a leaked token) everywhere

Plumbing:
  quackback import [all|claude|opencode|codex] [--days N] [--session ID]
  quackback maintain [--if-due] [--quiet]             import recent sessions + compact
  quackback compact [--dry-run] [--quiet]
  quackback stats [--json] | path | version
  quackback update [--check] [--version vX.Y.Z]       download, verify and install a release
  quackback serve                                     MCP server (stdio)
  quackback hook claude                               Claude Code hook handler (reads stdin)

Kinds: session, turn, task, pattern, decision, fix, dead_end, note, error.
Data lives in ~/.quackback (override with QUACKBACK_HOME); settings in ~/.quackback/config.toml.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]

	// The hook must never break the agent: always exit 0, log problems.
	if cmd == "hook" {
		os.Exit(runHook(args))
	}

	if err := run(cmd, args); err != nil {
		fmt.Fprintln(os.Stderr, "quackback:", err)
		os.Exit(1)
	}
}

func run(cmd string, args []string) error {
	switch cmd {
	case "-h", "--help", "help":
		fmt.Print(usage)
		return nil
	case "version", "--version":
		fmt.Println("quackback", version)
		return nil
	case "update":
		return cmdUpdate(args)
	}
	cfg, err := config.Load("")
	if err != nil {
		return err
	}
	switch cmd {
	case "path":
		fmt.Println(cfg.Home)
		return nil
	case "serve":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		if os.Getenv("QUACKBACK_AGENT") == "opencode" {
			// OpenCode starts this server on every launch: keep the sync plugin
			// in the format the installed OpenCode expects (1.x and 2.x differ).
			go func() {
				if changed, err := setup.RefreshOpenCodePlugin(); err != nil {
					hooks.LogError(cfg, fmt.Errorf("refresh opencode plugin: %w", err))
				} else if changed {
					fmt.Fprintln(os.Stderr, "quackback: updated the OpenCode plugin for this OpenCode version (takes effect next launch)")
				}
			}()
		}
		if cfg.Search.Semantic {
			go syncEmbeddings(ctx, cfg, func(err error) { hooks.LogError(cfg, err) })
		}
		return mcpserver.Serve(ctx, cfg, version)
	case "setup":
		return cmdSetup(args)
	case "record":
		return cmdRecord(cfg, args)
	case "outcome":
		return cmdOutcome(cfg, args)
	case "recall":
		return cmdRecall(cfg, args)
	case "recent":
		return cmdRecent(cfg, args)
	case "insights":
		return cmdInsights(cfg, args)
	case "search":
		return cmdSearch(cfg, args)
	case "sessions":
		return cmdSessions(cfg, args)
	case "session":
		return cmdSession(cfg, args)
	case "import":
		return cmdImport(cfg, args)
	case "maintain":
		return cmdMaintain(cfg, args)
	case "init":
		return cmdInit(cfg, args)
	case "sql":
		return cmdSQL(cfg, args)
	case "stats":
		return cmdStats(cfg, args)
	case "compact":
		return cmdCompact(cfg, args)
	case "forget":
		return cmdForget(cfg, args)
	case "embed":
		return cmdEmbed(cfg, args)
	}
	return fmt.Errorf("unknown command %q (see quackback help)", cmd)
}

// parse allows flags before and after positional arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func cwdRepo() string {
	cwd, _ := os.Getwd()
	r, _ := gitinfo.Detect(cwd)
	return r
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func runHook(args []string) int {
	cfg, err := config.Load("")
	if err != nil {
		fmt.Fprintln(os.Stderr, "quackback hook:", err)
		return 0
	}
	if len(args) == 0 || args[0] != "claude" {
		hooks.LogError(cfg, fmt.Errorf("unsupported hook source %v (only 'claude' for now)", args))
		return 0
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 32<<20))
	if err != nil {
		hooks.LogError(cfg, err)
		return 0
	}
	out, err := hooks.Run(cfg, raw)
	if err != nil {
		hooks.LogError(cfg, err)
	}
	if out != "" {
		fmt.Println(out)
	}
	return 0
}

func cmdSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	write := fs.Bool("write", false, "apply the changes instead of printing them")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: quackback setup <claude|codex|opencode> [--write]")
	}
	switch pos[0] {
	case "claude", "claude-code":
		return setup.Claude(os.Stdout, *write)
	case "codex":
		return setup.Codex(os.Stdout, *write)
	case "opencode":
		return setup.OpenCode(os.Stdout, *write)
	}
	return fmt.Errorf("unknown agent %q (claude, codex, opencode)", pos[0])
}

func cmdRecord(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	details := fs.String("details", "", "longer explanation")
	errText := fs.String("error-text", "", "original error message")
	errFile := fs.String("error-file", "", "read the error message from a file (- for stdin)")
	command := fs.String("command", "", "related command")
	files := fs.String("files", "", "comma-separated files")
	tags := fs.String("tags", "", "comma-separated tags")
	outcome := fs.String("outcome", "unknown", "worked, partial, reverted, unknown")
	agent := fs.String("agent", "", "agent name (default $QUACKBACK_AGENT or 'cli')")
	asJSON := fs.Bool("json", false, "print the stored event as JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return errors.New("usage: quackback record <kind> <summary> [flags]")
	}
	if *errFile != "" {
		var b []byte
		if *errFile == "-" {
			b, err = io.ReadAll(os.Stdin)
		} else {
			b, err = os.ReadFile(*errFile)
		}
		if err != nil {
			return err
		}
		*errText = string(b)
	}
	if *agent == "" {
		*agent = os.Getenv("QUACKBACK_AGENT")
		if *agent == "" {
			*agent = "cli"
		}
	}
	ev, err := store.Append(cfg, store.Input{
		Kind: pos[0], Summary: strings.Join(pos[1:], " "), Details: *details, ErrorText: *errText,
		Command: *command, Files: store.SplitList(*files), Tags: store.SplitList(*tags),
		Outcome: *outcome, Agent: *agent,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(ev)
	}
	fmt.Printf("recorded %s id=%s\n", ev.Kind, ev.ID)
	return nil
}

func cmdOutcome(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("outcome", flag.ContinueOnError)
	note := fs.String("note", "", "why")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New("usage: quackback outcome <id> <worked|partial|reverted|unknown> [--note N]")
	}
	summary := "outcome: " + pos[1]
	if *note != "" {
		summary += " — " + *note
	}
	if _, err := store.Append(cfg, store.Input{Kind: store.KindOutcome, Ref: pos[0], Outcome: pos[1], Summary: summary, Agent: "cli"}); err != nil {
		return err
	}
	fmt.Printf("marked %s as %s\n", pos[0], pos[1])
	return nil
}

func cmdRecall(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("recall", flag.ContinueOnError)
	repo := fs.String("repo", "", "only this repo (owner/name)")
	thisRepo := fs.Bool("this-repo", false, "only the current repo")
	days := fs.Int("days", 0, "only the last N days")
	kinds := fs.String("kinds", "", "comma-separated kinds")
	limit := fs.Int("limit", 0, "max results")
	asJSON := fs.Bool("json", false, "JSON output")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New("usage: quackback recall <query...>")
	}
	if *thisRepo {
		*repo = cwdRepo()
	}
	db, err := query.Open(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	q := strings.Join(pos, " ")
	hits, err := db.Recall(q, query.RecallOpts{
		Repo: *repo, CurrentRepo: cwdRepo(), Days: *days, Kinds: store.SplitList(*kinds), Limit: *limit,
		Semantic: semanticMatches(cfg, q),
	})
	if err != nil {
		return err
	}
	if *asJSON {
		if hits == nil {
			hits = []query.Hit{}
		}
		return printJSON(hits)
	}
	fmt.Println(format.Hits(hits, 600))
	return nil
}

func cmdRecent(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("recent", flag.ContinueOnError)
	thisRepo := fs.Bool("this-repo", false, "only the current repo")
	kinds := fs.String("kinds", "", "comma-separated kinds")
	limit := fs.Int("limit", 10, "max results")
	asJSON := fs.Bool("json", false, "JSON output")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	repo := ""
	if *thisRepo {
		repo = cwdRepo()
	}
	db, err := query.Open(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	hits, err := db.Recent(repo, store.SplitList(*kinds), *limit)
	if err != nil {
		return err
	}
	if *asJSON {
		if hits == nil {
			hits = []query.Hit{}
		}
		return printJSON(hits)
	}
	fmt.Println(format.Hits(hits, 300))
	return nil
}

func cmdInsights(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("insights", flag.ContinueOnError)
	thisRepo := fs.Bool("this-repo", false, "only the current repo")
	days := fs.Int("days", 30, "look back N days")
	asJSON := fs.Bool("json", false, "JSON output")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	repo := ""
	if *thisRepo {
		repo = cwdRepo()
	}
	db, err := query.Open(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	p, err := db.Insights(repo, *days, 10)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(p)
	}
	fmt.Println(format.Insights(p))
	return nil
}

func cmdSQL(cfg *config.Config, args []string) error {
	if len(args) == 0 {
		return errors.New(`usage: quackback sql "SELECT kind, count(*) FROM events GROUP BY 1"`)
	}
	db, err := query.Open(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.Query(strings.Join(args, " "))
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(cols, "\t"))
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		cells := make([]string, len(cols))
		for i, v := range vals {
			cells[i] = cell(v)
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	tw.Flush()
	return rows.Err()
}

func cell(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		return string(x)
	case time.Time:
		return x.Format("2006-01-02 15:04:05")
	case sql.RawBytes:
		return string(x)
	case string:
		return strings.Join(strings.Fields(x), " ")
	case []any, map[string]any:
		b, _ := json.Marshal(x)
		return string(b)
	}
	return fmt.Sprint(v)
}

func cmdStats(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	db, err := query.Open(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	s, err := db.Stats()
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(s)
	}
	fmt.Printf("home:      %s\nevents:    %d\nfiles:     %d raw, %d archive (%.1f KB)\n",
		s.Home, s.Events, s.RawFiles, s.ArchiveFiles, float64(s.Bytes)/1024)
	if s.Oldest != nil {
		fmt.Printf("range:     %s → %s\n", s.Oldest.Format("2006-01-02"), s.Newest.Format("2006-01-02"))
	}
	fmt.Printf("retention: raw %d days, archive %d days\n", cfg.RawDays, cfg.ArchiveDays)
	for k, n := range s.ByKind {
		fmt.Printf("  %-9s %d\n", k, n)
	}
	return nil
}

func cmdCompact(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("compact", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "show what would happen")
	ifDue := fs.Bool("if-due", false, "only if the last run was over a day ago")
	quiet := fs.Bool("quiet", false, "no output")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *ifDue && !compact.Due(cfg) {
		return nil
	}
	res, err := compact.Run(cfg, time.Time{}, *dry)
	if err != nil {
		return err
	}
	if *quiet {
		return nil
	}
	return printJSON(res)
}

func cmdSearch(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	thisRepo := fs.Bool("this-repo", false, "only the current repo")
	agent := fs.String("agent", "", "only this agent")
	days := fs.Int("days", 0, "only the last N days")
	limit := fs.Int("limit", 8, "max turns")
	asJSON := fs.Bool("json", false, "JSON output")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New("usage: quackback search <query...>")
	}
	repo := ""
	if *thisRepo {
		repo = cwdRepo()
	}
	db, err := openSynced(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	hits, err := db.SearchTranscripts(strings.Join(pos, " "), query.SearchOpts{Repo: repo, Agent: *agent, Days: *days, Limit: *limit})
	if err != nil {
		return err
	}
	if *asJSON {
		if hits == nil {
			hits = []query.TurnHit{}
		}
		return printJSON(hits)
	}
	fmt.Println(format.TurnHits(hits))
	return nil
}

func cmdSessions(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	thisRepo := fs.Bool("this-repo", false, "only the current repo")
	agent := fs.String("agent", "", "only this agent (claude-code, opencode, codex)")
	hours := fs.Int("hours", 72, "active in the last N hours (0 = any time)")
	limit := fs.Int("limit", 10, "max sessions")
	asJSON := fs.Bool("json", false, "JSON output")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	repo := ""
	if *thisRepo {
		repo = cwdRepo()
	}
	db, err := openSynced(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	list, err := db.ListSessions(repo, *agent, time.Duration(*hours)*time.Hour, *limit)
	if err != nil {
		return err
	}
	if *asJSON {
		if list == nil {
			list = []query.SessionInfo{}
		}
		return printJSON(list)
	}
	fmt.Println(format.Sessions(list))
	return nil
}

func cmdSession(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("session", flag.ContinueOnError)
	tail := fs.Bool("tail", false, "most recent context first (page backwards with --offset)")
	offset := fs.Int("offset", 0, "record offset from a previous page")
	maxChars := fs.Int("max-chars", 40000, "page size")
	meta := fs.Bool("meta", false, "include slash commands / system wrappers")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: quackback session <session-id | sess-<id> | turn-<id>> [--tail]")
	}
	db, err := openSynced(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	page, err := db.SessionContext(pos[0], *offset, *maxChars, *tail, *meta)
	if err != nil {
		return err
	}
	fmt.Print(page.Text)
	return nil
}

// openSynced pulls in recently active sessions before querying.
func openSynced(cfg *config.Config) (*query.DB, error) {
	if err := capture.SyncRecent(cfg, 2*time.Hour); err != nil {
		fmt.Fprintln(os.Stderr, "quackback: sync warning:", err)
	}
	return query.Open(cfg)
}

func cmdImport(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	days := fs.Int("days", 30, "only sessions active in the last N days (0 = all)")
	session := fs.String("session", "", "only this session id (opencode)")
	quiet := fs.Bool("quiet", false, "no output")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	which := "all"
	if len(pos) > 0 {
		which = pos[0]
	}
	counts := map[string]int{}
	switch which {
	case "all":
		counts, err = capture.ImportAll(cfg, *days)
	case "claude", "claude-code":
		counts[capture.AgentClaude], err = capture.ImportClaude(cfg, *days)
	case "opencode":
		counts[capture.AgentOpenCode], err = capture.ImportOpenCode(cfg, *days, *session)
	case "codex":
		counts[capture.AgentCodex], err = capture.ImportCodex(cfg, *days)
	default:
		return fmt.Errorf("unknown source %q (all, claude, opencode, codex)", which)
	}
	if !*quiet {
		for _, a := range []string{capture.AgentClaude, capture.AgentOpenCode, capture.AgentCodex} {
			if n, ok := counts[a]; ok {
				fmt.Printf("%-12s %d sessions synced\n", a, n)
			}
		}
	}
	return err
}

func cmdMaintain(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("maintain", flag.ContinueOnError)
	ifDue := fs.Bool("if-due", false, "only if compaction is due (compact_every_hours)")
	quiet := fs.Bool("quiet", false, "no output")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *ifDue && !compact.Due(cfg) {
		return nil
	}
	counts, ierr := capture.ImportAll(cfg, 2)
	res, err := compact.Run(cfg, time.Time{}, false)
	if err != nil {
		return err
	}
	if cfg.Search.Semantic {
		if err := cmdEmbed(cfg, []string{"--quiet"}); err != nil && !errors.Is(err, semantic.ErrBusy) {
			ierr = errors.Join(ierr, err)
		}
	}
	if !*quiet {
		_ = printJSON(map[string]any{"imported": counts, "compact": res})
	}
	return ierr
}

func cmdInit(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "apply without asking")
	days := fs.Int("days", 30, "import history from the last N days")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	found := setup.Detect()
	if len(found) == 0 {
		return errors.New("no supported agents found (Claude Code, OpenCode, Codex)")
	}
	fmt.Printf("Found: %s\n", strings.Join(found, ", "))
	fmt.Printf("quackback will:\n  - register its MCP server, hooks/plugin and slash commands for each\n  - import the last %d days of their sessions into %s\n", *days, cfg.Home)
	if !*yes {
		fmt.Print("Proceed? [y/N] ")
		var answer string
		_, _ = fmt.Scanln(&answer)
		if !strings.HasPrefix(strings.ToLower(answer), "y") {
			return errors.New("cancelled")
		}
	}
	for _, a := range found {
		fmt.Printf("\n== %s\n", a)
		var err error
		switch a {
		case "claude":
			err = setup.Claude(os.Stdout, true)
		case "opencode":
			err = setup.OpenCode(os.Stdout, true)
		case "codex":
			err = setup.Codex(os.Stdout, true)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "  %s setup failed: %v\n", a, err)
		}
	}
	fmt.Printf("\n== importing history\n")
	counts, err := capture.ImportAll(cfg, *days)
	for a, n := range counts {
		fmt.Printf("  %-12s %d sessions\n", a, n)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "  import warnings:", err)
	}
	fmt.Println("\nDone. Restart your agents to load quackback. Try: /where-was-i or /recall <topic>")
	return nil
}
