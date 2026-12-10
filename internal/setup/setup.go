// Package setup prints or writes the integration config for each supported agent.
package setup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// AgentsSnippet is appended to global AGENTS.md files (Codex / OpenCode).
const AgentsSnippet = `<!-- quackback:start -->
## Work memory (quackback)

You have persistent memory across sessions, days and repos via the ` + "`quackback`" + ` MCP tools. It's a record of past work: it can be stale or incomplete, so verify what it says.
- At the start of a task, call ` + "`recent`" + ` (this_repo: true) to see where the last session left off, and ` + "`recall`" + ` with a short description if it may have been done before.
- Before you finish, call ` + "`record`" + ` with kind "session": what was asked, what you did, and where you left off.
- As you go, record kind "pattern" (how things are done here), "decision" (and why), "fix" (include the error in error_text) and "dead_end" (what failed and why).
- If a memory proves wrong, call ` + "`mark_outcome`" + `.
<!-- quackback:end -->
`

// Binary returns the command to put in agent configs: "quackback" on PATH if that is us, else our absolute path.
func Binary() string {
	self, _ := os.Executable()
	selfReal, _ := filepath.EvalSymlinks(self)
	if p, err := exec.LookPath("quackback"); err == nil {
		if real, _ := filepath.EvalSymlinks(p); real == selfReal {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
		}
	}
	if self == "" {
		return "quackback"
	}
	return self
}

// --- Claude Code -------------------------------------------------------------------

type hookCmd struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
}

type hookGroup struct {
	Matcher string    `json:"matcher,omitempty"`
	Hooks   []hookCmd `json:"hooks"`
}

func claudeHooks(bin string) map[string]hookGroup {
	cmd := bin + " hook claude"
	h := func(matcher string, timeout int) hookGroup {
		return hookGroup{Matcher: matcher, Hooks: []hookCmd{{Type: "command", Command: cmd, Timeout: timeout}}}
	}
	return map[string]hookGroup{
		"PostToolUse":        h("Bash", 10),
		"PostToolUseFailure": h("Bash", 10),
		"UserPromptSubmit":   h("", 10),
		"SessionStart":       h("startup", 10),
		"Stop":               h("", 10),
		"SessionEnd":         h("", 5),
	}
}

var hookOrder = []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "PostToolUseFailure", "Stop", "SessionEnd"}

// Claude prints (or, with write, applies) the Claude Code integration.
func Claude(w io.Writer, write bool) error {
	bin := Binary()
	mcpArgs := []string{"mcp", "add", "--scope", "user", "quackback", "-e", "QUACKBACK_AGENT=claude-code", "--", bin, "serve"}
	hooks := claudeHooks(bin)
	if !write {
		fmt.Fprintf(w, "# 1. Register the MCP server (all projects):\nclaude %s\n\n", strings.Join(mcpArgs, " "))
		snippet := map[string]any{"hooks": map[string][]hookGroup{}}
		for _, ev := range hookOrder {
			snippet["hooks"].(map[string][]hookGroup)[ev] = []hookGroup{hooks[ev]}
		}
		b, _ := json.MarshalIndent(snippet, "", "  ")
		fmt.Fprintf(w, "# 2. Merge these hooks into ~/.claude/settings.json:\n%s\n\n", b)
		fmt.Fprintln(w, "# 3. Slash commands /recall, /where-was-i, /pull-session go in ~/.claude/commands/")
		fmt.Fprintln(w, "# Or let quackback do all of it:  quackback setup claude --write")
		return nil
	}

	home, _ := os.UserHomeDir()
	path := filepath.Join(home, ".claude", "settings.json")
	settings := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &settings); err != nil {
			return fmt.Errorf("%s is not valid JSON (%v); add the hooks by hand: quackback setup claude", path, err)
		}
		backup := fmt.Sprintf("%s.bak-%s", path, time.Now().Format("20060102-150405"))
		if err := os.WriteFile(backup, b, 0o600); err != nil {
			return err
		}
		fmt.Fprintf(w, "Backed up %s to %s\n", path, backup)
	}
	hk, _ := settings["hooks"].(map[string]any)
	if hk == nil {
		hk = map[string]any{}
	}
	added := 0
	for _, ev := range hookOrder {
		groups, _ := hk[ev].([]any)
		if containsQuackback(groups) {
			continue
		}
		var g any
		b, _ := json.Marshal(hooks[ev])
		_ = json.Unmarshal(b, &g)
		hk[ev] = append(groups, g)
		added++
	}
	settings["hooks"] = hk
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(settings); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		return err
	}
	fmt.Fprintf(w, "Added %d hook(s) to %s\n", added, path)
	if err := writeCommands(w, filepath.Join(home, ".claude", "commands"), true); err != nil {
		return err
	}

	if _, err := exec.LookPath("claude"); err != nil {
		fmt.Fprintf(w, "claude CLI not found on PATH; register the MCP server with:\n  claude %s\n", strings.Join(mcpArgs, " "))
		return nil
	}
	out, err := exec.Command("claude", mcpArgs...).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "already exists") {
		return fmt.Errorf("claude mcp add failed: %v\n%s", err, out)
	}
	fmt.Fprintf(w, "MCP server: %s\n", strings.TrimSpace(string(out)))
	return nil
}

// containsQuackback reports whether any hook command is a quackback Claude hook
// (whatever path the binary was installed at).
func containsQuackback(groups []any) bool {
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		hs, _ := gm["hooks"].([]any)
		for _, h := range hs {
			hm, _ := h.(map[string]any)
			if cmd, _ := hm["command"].(string); strings.HasSuffix(strings.TrimSpace(cmd), " hook claude") {
				return true
			}
		}
	}
	return false
}

// --- Codex -------------------------------------------------------------------------

// Codex prints (or appends) the Codex CLI MCP config.
func Codex(w io.Writer, write bool) error {
	block := fmt.Sprintf(`
[mcp_servers.quackback]
command = %q
args = ["serve"]
env = { QUACKBACK_AGENT = "codex" }
`, Binary())
	home, _ := os.UserHomeDir()
	cfgPath := filepath.Join(home, ".codex", "config.toml")
	agentsPath := filepath.Join(home, ".codex", "AGENTS.md")
	if !write {
		fmt.Fprintf(w, "# 1. Add to %s:%s\n", cfgPath, block)
		fmt.Fprintf(w, "# 2. Append to %s (tells Codex when to use it):\n\n%s\n", agentsPath, AgentsSnippet)
		fmt.Fprintln(w, "# 3. Slash commands /recall, /where-was-i, /pull-session go in ~/.codex/prompts/")
		fmt.Fprintln(w, "# Or let quackback do all of it:  quackback setup codex --write")
		return nil
	}
	if err := appendOnce(w, cfgPath, "[mcp_servers.quackback]", block); err != nil {
		return err
	}
	if err := writeCommands(w, filepath.Join(home, ".codex", "prompts"), true); err != nil {
		return err
	}
	return appendOnce(w, agentsPath, "<!-- quackback:start -->", "\n"+AgentsSnippet)
}

// --- OpenCode ----------------------------------------------------------------------

// OpenCode prints (or merges) the OpenCode MCP config.
func OpenCode(w io.Writer, write bool) error {
	entry := map[string]any{
		"type":        "local",
		"command":     []string{Binary(), "serve"},
		"enabled":     true,
		"environment": map[string]string{"QUACKBACK_AGENT": "opencode"},
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".config", "opencode")
	cfgPath := filepath.Join(dir, "opencode.json")
	agentsPath := filepath.Join(dir, "AGENTS.md")
	if !write {
		b, _ := json.MarshalIndent(map[string]any{"mcp": map[string]any{"quackback": entry}}, "", "  ")
		fmt.Fprintf(w, "# 1. Merge into %s:\n%s\n\n", cfgPath, b)
		fmt.Fprintf(w, "# 2. Append to %s (tells OpenCode when to use it):\n\n%s\n", agentsPath, AgentsSnippet)
		fmt.Fprintf(w, "# 3. A plugin that syncs each session after every response: %s\n", filepath.Join(dir, "plugins", "quackback.js"))
		fmt.Fprintln(w, "# 4. Slash commands /recall, /where-was-i, /pull-session go in ~/.config/opencode/commands/")
		fmt.Fprintln(w, "# Or let quackback do all of it:  quackback setup opencode --write")
		return nil
	}
	pluginPath := filepath.Join(dir, "plugins", "quackback.js")
	if err := os.MkdirAll(filepath.Dir(pluginPath), 0o755); err != nil {
		return err
	}
	major := OpenCodeMajor()
	if b, err := os.ReadFile(pluginPath); err == nil && !strings.Contains(string(b), pluginMarker) {
		fmt.Fprintf(w, "Left %s alone: it wasn't written by quackback\n", pluginPath)
	} else {
		if err := os.WriteFile(pluginPath, []byte(openCodePlugin(Binary(), major)), 0o644); err != nil {
			return err
		}
		format := "1.x"
		if major >= 2 {
			format = "2.x"
		}
		fmt.Fprintf(w, "Installed session-sync plugin %s (OpenCode %s format)\n", pluginPath, format)
	}
	if err := writeCommands(w, filepath.Join(dir, "commands"), false); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "opencode.jsonc")); err == nil {
		b, _ := json.MarshalIndent(map[string]any{"mcp": map[string]any{"quackback": entry}}, "", "  ")
		fmt.Fprintf(w, "Found opencode.jsonc, which can't be merged safely (comments). Add this to it by hand:\n%s\n", b)
		return appendOnce(w, agentsPath, "<!-- quackback:start -->", "\n"+AgentsSnippet)
	}
	cfg := map[string]any{"$schema": "https://opencode.ai/config.json"}
	if b, err := os.ReadFile(cfgPath); err == nil {
		if err := json.Unmarshal(b, &cfg); err != nil {
			return fmt.Errorf("%s is not plain JSON (%v); add the snippet by hand: quackback setup opencode", cfgPath, err)
		}
		backup := fmt.Sprintf("%s.bak-%s", cfgPath, time.Now().Format("20060102-150405"))
		if err := os.WriteFile(backup, b, 0o600); err != nil {
			return err
		}
		fmt.Fprintf(w, "Backed up %s to %s\n", cfgPath, backup)
	}
	servers, _ := cfg["mcp"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if _, ok := servers["quackback"]; ok {
		fmt.Fprintf(w, "%s already has quackback\n", cfgPath)
	} else {
		servers["quackback"] = entry
		cfg["mcp"] = servers
		b, _ := json.MarshalIndent(cfg, "", "  ")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(cfgPath, append(b, '\n'), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(w, "Added quackback to %s\n", cfgPath)
	}
	return appendOnce(w, agentsPath, "<!-- quackback:start -->", "\n"+AgentsSnippet)
}

func appendOnce(w io.Writer, path, marker, content string) error {
	existing, _ := os.ReadFile(path)
	if bytes.Contains(existing, []byte(marker)) {
		fmt.Fprintf(w, "%s already set up\n", path)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		return err
	}
	fmt.Fprintf(w, "Updated %s\n", path)
	return nil
}
