// Package mcpserver exposes quackback to any MCP client (Claude Code, Codex, OpenCode, ...).
package mcpserver

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gfuener/quack-back/internal/capture"
	"github.com/gfuener/quack-back/internal/compact"
	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/format"
	"github.com/gfuener/quack-back/internal/gitinfo"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/semantic"
	"github.com/gfuener/quack-back/internal/store"
)

// Instructions are sent to the client at connect time.
const Instructions = `quackback is persistent work memory that carries context across sessions, days, repos and
coding agents. It is a record of past work, not ground truth: memories can be stale, incomplete or wrong.

- When starting work, or when a task feels familiar, call recall with a short description (or recent with
  this_repo=true to see where the last session left off). Treat results as leads and verify them.
- Full transcripts are stored too. When a memory looks relevant, call session_context with its id
  (sess-..., turn-..., or a session id) to read the complete original context, then extract only what
  matters for the current task. search_transcripts does full-text search across all transcripts.
- To use context from another session that is running right now (another terminal or agent), call
  sessions to find it, then session_context with tail=true to read its most recent context.
- When you finish a meaningful chunk of work, call record with kind="session": what was asked, what was done,
  and where things were left (next steps, open questions). Claude Code records sessions automatically, so
  this matters most in other agents.
- Record reusable knowledge as you go: kind="pattern" for how something is done here (conventions,
  approaches), kind="decision" for choices and their reasons, kind="fix" for a problem and its solution
  (put the original error in error_text), kind="dead_end" for an approach that failed and why.
- If a recalled memory turns out wrong or a change gets reverted, call mark_outcome.
- Keep entries short and specific. Never record secrets.`

type recallIn struct {
	Query    string   `json:"query" jsonschema:"what you are looking for: a task or feature description, keywords, or an error message"`
	Repo     string   `json:"repo,omitempty" jsonschema:"only search this repo (owner/name); default searches all repos and boosts the current one"`
	ThisRepo bool     `json:"this_repo,omitempty" jsonschema:"only search the current repo"`
	Days     int      `json:"days,omitempty" jsonschema:"only the last N days"`
	Kinds    []string `json:"kinds,omitempty" jsonschema:"only these kinds: session, task, pattern, decision, fix, dead_end, note, error"`
	Limit    int      `json:"limit,omitempty" jsonschema:"max results (default 5)"`
}

type recordIn struct {
	Kind      string   `json:"kind" jsonschema:"one of: session, task, pattern, decision, fix, dead_end, note, error"`
	Summary   string   `json:"summary" jsonschema:"one or two sentences: what was done and where it was left / how something is done here / the decision and why / the problem and the fix / what failed and why"`
	Details   string   `json:"details,omitempty" jsonschema:"optional longer explanation, commands, snippets"`
	ErrorText string   `json:"error_text,omitempty" jsonschema:"the original error message, so the same error is recognized next time"`
	Command   string   `json:"command,omitempty" jsonschema:"relevant command, if any"`
	Files     []string `json:"files,omitempty" jsonschema:"files involved (repo-relative)"`
	Tags      []string `json:"tags,omitempty" jsonschema:"short keywords, e.g. library or subsystem names"`
	Outcome   string   `json:"outcome,omitempty" jsonschema:"worked, partial, reverted or unknown (default unknown)"`
}

type markIn struct {
	ID      string `json:"id" jsonschema:"id of the event, as shown by recall / recent"`
	Outcome string `json:"outcome" jsonschema:"worked, partial, reverted or unknown"`
	Note    string `json:"note,omitempty" jsonschema:"why"`
}

type sessionsIn struct {
	ThisRepo bool   `json:"this_repo,omitempty" jsonschema:"only sessions in the current repo"`
	Agent    string `json:"agent,omitempty" jsonschema:"only this agent: claude-code, opencode, codex"`
	Hours    int    `json:"hours,omitempty" jsonschema:"only sessions active in the last N hours (default 72)"`
	Limit    int    `json:"limit,omitempty" jsonschema:"max sessions (default 10)"`
}

type contextIn struct {
	Ref         string `json:"ref" jsonschema:"a session id (or unique prefix), sess-<id>, or turn-<id> (just that turn)"`
	Tail        bool   `json:"tail,omitempty" jsonschema:"start from the most recent context and page backwards (use for live sessions)"`
	Offset      int    `json:"offset,omitempty" jsonschema:"record offset from a previous page's hint"`
	MaxChars    int    `json:"max_chars,omitempty" jsonschema:"page size in characters (default 40000)"`
	IncludeMeta bool   `json:"include_meta,omitempty" jsonschema:"include slash commands and system wrapper messages"`
}

type searchIn struct {
	Query    string `json:"query" jsonschema:"words to find anywhere in past transcripts (prompts, responses, tool calls and output)"`
	ThisRepo bool   `json:"this_repo,omitempty" jsonschema:"only the current repo"`
	Agent    string `json:"agent,omitempty" jsonschema:"only this agent: claude-code, opencode, codex"`
	Days     int    `json:"days,omitempty" jsonschema:"only the last N days"`
	Limit    int    `json:"limit,omitempty" jsonschema:"max turns (default 8)"`
}

type insightsIn struct {
	ThisRepo bool `json:"this_repo,omitempty" jsonschema:"only the current repo"`
	Days     int  `json:"days,omitempty" jsonschema:"look back N days (default 30)"`
}

type recentIn struct {
	ThisRepo bool     `json:"this_repo,omitempty" jsonschema:"only the current repo"`
	Kinds    []string `json:"kinds,omitempty" jsonschema:"only these kinds (default: everything except raw errors)"`
	Limit    int      `json:"limit,omitempty" jsonschema:"max results (default 10)"`
}

// Tool annotations tell MCP hosts how a tool behaves, so they can decide what
// needs the user's confirmation. All four hints are set explicitly: some
// directories reject tools that leave any of them to the defaults.
//
// "Read-only" tools may first sync recently active agent sessions into
// quackback's own store (see open in New); they never change anything else.
// No tool touches the network ("open world" is false for all of them).
func readOnly(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, DestructiveHint: ptr(false), IdempotentHint: true, OpenWorldHint: ptr(false)}
}

// appends is for tools that add a memory. Nothing is ever overwritten or deleted,
// so they are not destructive. idempotent: repeating the call changes nothing more.
func appends(title string, idempotent bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: false, DestructiveHint: ptr(false), IdempotentHint: idempotent, OpenWorldHint: ptr(false)}
}

func ptr[T any](v T) *T { return &v }

func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// New builds the server. cwd decides the "current repo" for boosting and this_repo filters.
func New(cfg *config.Config, cwd string, version string) *mcp.Server {
	agent := store.AgentFromEnv()
	currentRepo := func() string { r, _ := gitinfo.Detect(cwd); return r }
	// Sync on read: pull in recently active sessions (any agent, any terminal)
	// before answering, so live context from elsewhere is never stale.
	var lastSync time.Time
	var syncMu sync.Mutex
	open := func() (*query.DB, error) {
		syncMu.Lock()
		if time.Since(lastSync) > 5*time.Second {
			_ = capture.SyncRecent(cfg, 2*time.Hour)
			lastSync = time.Now()
		}
		syncMu.Unlock()
		return query.Open(cfg)
	}

	var eng *semantic.Engine // one per server: the model is loaded on first use and kept
	if cfg.Search.Semantic {
		eng = semantic.New(cfg)
	}

	s := mcp.NewServer(&mcp.Implementation{Name: "quackback", Version: version},
		&mcp.ServerOptions{Instructions: Instructions})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "recall",
		Annotations: readOnly("Recall past work"),
		Description: "Search past work across sessions, days, repos and agents: session summaries, commits/tasks, patterns, decisions, fixes, dead ends, errors. Use it when starting a task that may have been done before, or when an error looks familiar.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recallIn) (*mcp.CallToolResult, any, error) {
		db, err := open()
		if err != nil {
			return nil, nil, err
		}
		defer db.Close()
		repo := in.Repo
		if in.ThisRepo {
			repo = currentRepo()
		}
		var sem map[string]float64
		if eng != nil {
			sem, _ = eng.Search(ctx, in.Query, semantic.Candidates) // on failure, keywords only
		}
		hits, err := db.Recall(in.Query, query.RecallOpts{
			Repo: repo, CurrentRepo: currentRepo(), Days: in.Days, Kinds: in.Kinds, Limit: in.Limit,
			Semantic: sem,
		})
		if err != nil {
			return nil, nil, err
		}
		return textResult(format.Hits(hits, 600)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "record",
		Annotations: appends("Record a memory", false),
		Description: "Save something worth remembering beyond this session: a session summary (what was done, where it was left), a pattern (how something is done here), a decision, a task, a fix, a dead_end (an approach that failed and why), or a note.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recordIn) (*mcp.CallToolResult, any, error) {
		if in.Kind == store.KindOutcome {
			return nil, nil, fmt.Errorf("use mark_outcome to change an outcome")
		}
		ev, err := store.Append(cfg, store.Input{
			Kind: in.Kind, Summary: in.Summary, Details: in.Details, ErrorText: in.ErrorText,
			Command: in.Command, Files: in.Files, Tags: in.Tags, Outcome: in.Outcome,
			Agent: agent, Cwd: cwd,
		})
		if err != nil {
			return nil, nil, err
		}
		msg := fmt.Sprintf("Recorded %s id=%s", ev.Kind, ev.ID)
		if ev.ErrorSig != "" {
			msg += " (error signature " + ev.ErrorSig + ")"
		}
		return textResult(msg), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "mark_outcome",
		Annotations: appends("Mark a memory's outcome", true),
		Description: "Update whether a remembered fix/decision actually worked (worked, partial, reverted, unknown). Reverted memories are ranked down.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in markIn) (*mcp.CallToolResult, any, error) {
		summary := "outcome: " + in.Outcome
		if in.Note != "" {
			summary += " — " + in.Note
		}
		if _, err := store.Append(cfg, store.Input{
			Kind: store.KindOutcome, Ref: strings.TrimSpace(in.ID), Outcome: in.Outcome,
			Summary: summary, Agent: agent, Cwd: cwd,
		}); err != nil {
			return nil, nil, err
		}
		return textResult(fmt.Sprintf("Marked %s as %s", in.ID, in.Outcome)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "insights",
		Annotations: readOnly("Work insights"),
		Description: "Summarize the last N days: where work happened (repos), recurring themes (tags), files that keep coming up, recurring errors (and whether a fix exists), commands that keep failing, per-agent stats.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in insightsIn) (*mcp.CallToolResult, any, error) {
		db, err := open()
		if err != nil {
			return nil, nil, err
		}
		defer db.Close()
		repo := ""
		if in.ThisRepo {
			repo = currentRepo()
		}
		p, err := db.Insights(repo, in.Days, 8)
		if err != nil {
			return nil, nil, err
		}
		return textResult(format.Insights(p)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "recent",
		Annotations: readOnly("Recent memories"),
		Description: "List the latest memories (sessions, tasks, patterns, decisions...) to see what was done lately and where the last session left off.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recentIn) (*mcp.CallToolResult, any, error) {
		db, err := open()
		if err != nil {
			return nil, nil, err
		}
		defer db.Close()
		repo := ""
		if in.ThisRepo {
			repo = currentRepo()
		}
		hits, err := db.Recent(repo, in.Kinds, in.Limit)
		if err != nil {
			return nil, nil, err
		}
		return textResult(format.Hits(hits, 300)), nil, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "sessions",
		Annotations: readOnly("List sessions"),
		Description: "List recent and currently active sessions across all agents and terminals (Claude Code, OpenCode, Codex). Use it to find another session whose context you want to pull in.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in sessionsIn) (*mcp.CallToolResult, any, error) {
		db, err := open()
		if err != nil {
			return nil, nil, err
		}
		defer db.Close()
		repo := ""
		if in.ThisRepo {
			repo = currentRepo()
		}
		hours := in.Hours
		if hours <= 0 {
			hours = 72
		}
		list, err := db.ListSessions(repo, in.Agent, time.Duration(hours)*time.Hour, in.Limit)
		if err != nil {
			return nil, nil, err
		}
		// The caller can't name its own session id; flag the best guess so it
		// isn't mistaken for "the other terminal": the most recently active
		// session of the same agent in the same working directory.
		for i := range list {
			if list[i].Agent == agent && list[i].Active && (list[i].Cwd == "" || list[i].Cwd == cwd) {
				list[i].LikelySelf = true
				break
			}
		}
		return textResult(format.Sessions(list)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "session_context",
		Annotations: readOnly("Read a session transcript"),
		Description: "Read the full original transcript of a past or running session (or one turn): prompts, responses, tool calls and output. Paged; extract only what is relevant to the current task.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in contextIn) (*mcp.CallToolResult, any, error) {
		db, err := open()
		if err != nil {
			return nil, nil, err
		}
		defer db.Close()
		page, err := db.SessionContext(in.Ref, in.Offset, in.MaxChars, in.Tail, in.IncludeMeta)
		if err != nil {
			return nil, nil, err
		}
		return textResult(page.Text), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_transcripts",
		Annotations: readOnly("Search transcripts"),
		Description: "Full-text search across all stored transcripts (every prompt, response, tool call and output, all agents). Returns matching turns; read one with session_context(turn-<id>).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, any, error) {
		db, err := open()
		if err != nil {
			return nil, nil, err
		}
		defer db.Close()
		repo := ""
		if in.ThisRepo {
			repo = currentRepo()
		}
		hits, err := db.SearchTranscripts(in.Query, query.SearchOpts{Repo: repo, Agent: in.Agent, Days: in.Days, Limit: in.Limit})
		if err != nil {
			return nil, nil, err
		}
		return textResult(format.TurnHits(hits)), nil, nil
	})
	return s
}

// Serve runs the server on stdio.
func Serve(ctx context.Context, cfg *config.Config, version string) error {
	cwd, _ := os.Getwd()
	// Agents without hooks (OpenCode, Codex) get their history imported when
	// their MCP server starts; housekeeping runs too when it is due.
	go func() {
		_ = capture.SyncRecent(cfg, 72*time.Hour)
		if compact.Due(cfg) {
			_, _ = compact.Run(cfg, time.Time{}, false)
		}
	}()
	return New(cfg, cwd, version).Run(ctx, &mcp.StdioTransport{})
}
