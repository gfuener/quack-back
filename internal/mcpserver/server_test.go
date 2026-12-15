package mcpserver

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gfuener/quack-back/internal/capture"
	"github.com/gfuener/quack-back/internal/config"
)

// connect starts the server in memory over a store holding one captured
// session, with agent sources pointed at empty directories.
func connect(t *testing.T) *mcp.ClientSession {
	t.Helper()
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	cfg.Sources = config.Sources{ClaudeProjectsDir: filepath.Join(src, "claude"),
		OpenCodeDBPath: filepath.Join(src, "opencode.db"), CodexSessionsDir: filepath.Join(src, "codex")}

	s, err := capture.Open(cfg, "claude-code", "mcp-test-session", "/src/mcp-test-session")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-10 * time.Minute)
	s.Add(capture.Entry{Key: "1", TS: now, Role: capture.RoleUser, Text: "add token bucket rate limiting to the gateway", Cwd: t.TempDir()})
	s.Add(capture.Entry{Key: "2", TS: now.Add(time.Minute), Role: capture.RoleAssistant, Text: "Added a token bucket limiter per API key."})
	s.Add(capture.Entry{Key: "3", TS: now.Add(time.Minute), Role: capture.RoleTitle, Text: "Gateway rate limiting"})
	if err := s.Finish(""); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := New(cfg, t.TempDir(), "test").Connect(ctx, serverT, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	if res.IsError {
		t.Fatalf("%s returned an error: %s", name, b.String())
	}
	return b.String()
}

func TestToolAnnotations(t *testing.T) {
	cs := connect(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	writes := map[string]bool{"record": true, "mark_outcome": true}
	if len(res.Tools) != 8 {
		t.Fatalf("want 8 tools, got %d", len(res.Tools))
	}
	for _, tool := range res.Tools {
		a := tool.Annotations
		if a == nil || a.Title == "" || a.DestructiveHint == nil || a.OpenWorldHint == nil {
			t.Errorf("%s: every hint must be set explicitly: %+v", tool.Name, a)
			continue
		}
		if a.ReadOnlyHint == writes[tool.Name] {
			t.Errorf("%s: readOnlyHint = %v", tool.Name, a.ReadOnlyHint)
		}
		if *a.DestructiveHint || *a.OpenWorldHint {
			t.Errorf("%s: no tool deletes data or reaches the network", tool.Name)
		}
	}
}

// TestEveryTool calls each tool by name against a small store.
func TestEveryTool(t *testing.T) {
	cs := connect(t)
	called := map[string]bool{}
	run := func(name string, args map[string]any, want string) string {
		called[name] = true
		out := call(t, cs, name, args)
		if !strings.Contains(out, want) {
			t.Errorf("%s: want %q in output:\n%s", name, want, out)
		}
		return out
	}

	out := run("record", map[string]any{"kind": "pattern", "summary": "Rate limits live in the gateway middleware", "tags": []string{"gateway"}}, "Recorded pattern")
	id := regexp.MustCompile(`id=(\S+)`).FindStringSubmatch(out)
	if id == nil {
		t.Fatalf("no id in %q", out)
	}
	run("mark_outcome", map[string]any{"id": id[1], "outcome": "worked", "note": "used twice"}, "Marked "+id[1]+" as worked")
	run("recall", map[string]any{"query": "token bucket rate limiting"}, "Gateway rate limiting")
	run("recent", map[string]any{"kinds": []string{"pattern"}}, "Rate limits live in the gateway middleware")
	run("insights", map[string]any{"days": 7}, "")
	run("sessions", map[string]any{"hours": 24}, "mcp-test-session")
	run("session_context", map[string]any{"ref": "mcp-test-session", "tail": true}, "token bucket limiter per API key")
	run("search_transcripts", map[string]any{"query": "token bucket"}, "add token bucket rate limiting")

	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if !called[tool.Name] {
			t.Errorf("tool %s has no test call", tool.Name)
		}
	}
}
