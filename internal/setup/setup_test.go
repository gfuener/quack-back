package setup

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sandbox points HOME at a temp dir and hides the real `claude` CLI.
func sandbox(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	return home
}

func TestClaudeWriteMergesAndIsIdempotent(t *testing.T) {
	home := sandbox(t)
	path := filepath.Join(home, ".claude", "settings.json")
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	existing := `{"model":"opus","hooks":{"Stop":[{"hooks":[{"type":"command","command":"say done"}]}]}}`
	_ = os.WriteFile(path, []byte(existing), 0o600)

	for i := 0; i < 2; i++ {
		if err := Claude(io.Discard, true); err != nil {
			t.Fatal(err)
		}
	}
	var s map[string]any
	b, _ := os.ReadFile(path)
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	if s["model"] != "opus" {
		t.Fatal("unrelated settings lost")
	}
	hooks := s["hooks"].(map[string]any)
	stop := hooks["Stop"].([]any)
	if len(stop) != 2 || !strings.Contains(string(b), "say done") {
		t.Fatalf("existing Stop hook not preserved or duplicated: %v", stop)
	}
	for _, ev := range hookOrder {
		if strings.Count(mustJSON(hooks[ev]), "hook claude") != 1 {
			t.Fatalf("%s: want exactly one quackback hook, got %s", ev, mustJSON(hooks[ev]))
		}
	}
	backups, _ := filepath.Glob(path + ".bak-*")
	if len(backups) == 0 {
		t.Fatal("no backup written")
	}
}

func TestCodexAndOpenCodeWrite(t *testing.T) {
	home := sandbox(t)
	for i := 0; i < 2; i++ {
		if err := Codex(io.Discard, true); err != nil {
			t.Fatal(err)
		}
		if err := OpenCode(io.Discard, true); err != nil {
			t.Fatal(err)
		}
	}
	toml, _ := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if strings.Count(string(toml), "[mcp_servers.quackback]") != 1 {
		t.Fatalf("codex config: %s", toml)
	}
	oc, _ := os.ReadFile(filepath.Join(home, ".config", "opencode", "opencode.json"))
	var cfg map[string]any
	if err := json.Unmarshal(oc, &cfg); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg["mcp"].(map[string]any)["quackback"]; !ok {
		t.Fatalf("opencode config: %s", oc)
	}
	plugin, _ := os.ReadFile(filepath.Join(home, ".config", "opencode", "plugins", "quackback.js"))
	if !strings.Contains(string(plugin), "session.idle") || !strings.Contains(string(plugin), "import opencode --session") {
		t.Fatalf("opencode plugin: %s", plugin)
	}
	for _, dir := range []string{".config/opencode/commands", ".codex/prompts"} {
		for _, c := range []string{"recall", "where-was-i", "pull-session"} {
			b, err := os.ReadFile(filepath.Join(home, dir, c+".md"))
			if err != nil || !strings.Contains(string(b), "$ARGUMENTS") || !strings.Contains(string(b), commandMarker) {
				t.Fatalf("%s/%s.md: %v", dir, c, err)
			}
		}
	}
	// A user's own command with the same name is never overwritten.
	mine := filepath.Join(home, ".codex", "prompts", "recall.md")
	_ = os.WriteFile(mine, []byte("my own recall prompt"), 0o644)
	if err := Codex(io.Discard, true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(mine); string(b) != "my own recall prompt" {
		t.Fatal("user's command was overwritten")
	}
	agents, _ := os.ReadFile(filepath.Join(home, ".codex", "AGENTS.md"))
	if strings.Count(string(agents), "quackback:start") != 1 {
		t.Fatal("AGENTS.md snippet missing or duplicated")
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// fakeOpenCode puts an `opencode` on PATH that reports the given version.
func fakeOpenCode(t *testing.T, version string) {
	t.Helper()
	dir := os.Getenv("PATH")
	script := "#!/bin/sh\necho '" + version + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestOpenCodePluginMatchesVersion(t *testing.T) {
	home := sandbox(t)
	plugin := filepath.Join(home, ".config", "opencode", "plugins", "quackback.js")
	read := func() string { b, _ := os.ReadFile(plugin); return string(b) }

	fakeOpenCode(t, "1.18.20")
	if err := OpenCode(io.Discard, true); err != nil {
		t.Fatal(err)
	}
	if p := read(); !strings.Contains(p, "export const Quackback") || strings.Contains(p, "export default") {
		t.Fatalf("1.x plugin expected:\n%s", p)
	}

	// OpenCode is upgraded to 2.x: the next `quackback serve` rewrites the plugin.
	fakeOpenCode(t, "opencode v2.5.1")
	if changed, err := RefreshOpenCodePlugin(); err != nil || !changed {
		t.Fatalf("refresh: changed=%v err=%v", changed, err)
	}
	p := read()
	for _, want := range []string{"export default", `id: "quackback.sync"`, "ctx.event.subscribe", "session.execution.succeeded", `"import", "opencode", "--session"`} {
		if !strings.Contains(p, want) {
			t.Fatalf("2.x plugin missing %q:\n%s", want, p)
		}
	}
	if changed, _ := RefreshOpenCodePlugin(); changed {
		t.Fatal("refresh should be a no-op when the plugin already matches")
	}

	// A plugin file the user wrote is never touched.
	_ = os.WriteFile(plugin, []byte("// my own plugin"), 0o644)
	fakeOpenCode(t, "1.18.20")
	if changed, _ := RefreshOpenCodePlugin(); changed || read() != "// my own plugin" {
		t.Fatal("user's plugin must not be rewritten")
	}
	if err := OpenCode(io.Discard, true); err != nil || read() != "// my own plugin" {
		t.Fatal("setup must not overwrite the user's plugin")
	}
}
