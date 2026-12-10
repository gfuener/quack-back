package setup

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Detect lists the supported agents that look installed.
func Detect() []string {
	home, _ := os.UserHomeDir()
	has := func(bin string, dirs ...string) bool {
		if _, err := exec.LookPath(bin); err == nil {
			return true
		}
		for _, d := range dirs {
			if _, err := os.Stat(filepath.Join(home, d)); err == nil {
				return true
			}
		}
		return false
	}
	var out []string
	if has("claude", ".claude") {
		out = append(out, "claude")
	}
	if has("opencode", ".config/opencode", ".local/share/opencode") {
		out = append(out, "opencode")
	}
	if has("codex", ".codex") {
		out = append(out, "codex")
	}
	return out
}

const commandMarker = "<!-- installed by quackback; edit freely, delete this line to stop updates -->"

type slashCommand struct {
	name, description, hint, body string
}

var slashCommands = []slashCommand{
	{
		name:        "recall",
		description: "Find past work related to a topic (all sessions, repos and agents) and brief me",
		hint:        "<topic, task or error>",
		body: `Use the quackback MCP tools to find past work related to: $ARGUMENTS

1. Call ` + "`recall`" + ` with that topic. If results are thin, also call ` + "`search_transcripts`" + `.
2. For the most relevant hits, read the original context with ` + "`session_context`" + ` (pass the sess-/turn- id).
3. Give me a short brief of what is relevant to my current work: what was done, patterns and decisions,
   what failed (dead ends), and open threads. Cite the session/turn ids. Flag anything that looks stale.

Don't start changing anything yet.`,
	},
	{
		name:        "where-was-i",
		description: "Summarize where I left off in this repo (latest sessions, any agent)",
		hint:        "",
		body: `Use the quackback MCP tools to work out where I left off in this repo.

1. Call ` + "`sessions`" + ` with this_repo=true, and ` + "`recent`" + ` with this_repo=true.
2. Read the most recent other session with ` + "`session_context`" + ` (tail=true).
3. Tell me briefly: what I was working on, what got done, what was in progress, and likely next steps.
   $ARGUMENTS`,
	},
	{
		name:        "pull-session",
		description: "Bring context from another session (another terminal or agent) into this one",
		hint:        "[which session: topic, agent or id]",
		body: `I want to use context from another session in this one. Which session: $ARGUMENTS

1. Call the quackback ` + "`sessions`" + ` tool to list active and recent sessions (ignore this session).
   Pick the one I mean; if it is ambiguous, show me the candidates and ask.
2. Read it with ` + "`session_context`" + ` using tail=true (page further back if needed).
3. Bring over only what matters for what I'm doing here: the goal, current state, decisions made,
   key files, useful commands, and open problems. Summarize that, then continue with my request.`,
	},
}

func writeCommands(w io.Writer, dir string, withHint bool) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, c := range slashCommands {
		path := filepath.Join(dir, c.name+".md")
		if b, err := os.ReadFile(path); err == nil && !strings.Contains(string(b), commandMarker) {
			fmt.Fprintf(w, "Skipped %s (exists and was not installed by quackback)\n", path)
			continue
		}
		var front strings.Builder
		front.WriteString("---\ndescription: " + c.description + "\n")
		if withHint && c.hint != "" {
			front.WriteString("argument-hint: " + c.hint + "\n")
		}
		front.WriteString("---\n")
		content := front.String() + c.body + "\n\n" + commandMarker + "\n"
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(w, "Slash commands /recall, /where-was-i, /pull-session in %s\n", dir)
	return nil
}

// pluginMarker identifies plugin files written by quackback; only those are
// ever rewritten.
const pluginMarker = "// Installed by quackback"

// openCodePlugin returns the session-sync plugin for the given OpenCode major
// version. The two formats are incompatible: 1.x loads named-export functions
// that receive Bun's $ and return { event }, while 2.x requires a default
// export { id, setup(ctx) } and delivers events through ctx.event.subscribe.
func openCodePlugin(bin string, major int) string {
	if major >= 2 {
		return pluginMarker + ` (OpenCode 2.x format): copies OpenCode sessions into
// quackback after every step and response, so other sessions see them right away.
// Delete this file to turn it off. quackback rewrites it if OpenCode's version changes.
import { spawn } from "node:child_process"

const BIN = ` + fmt.Sprintf("%q", bin) + `
// End of a turn: sync right away (opencode run exits right after it).
const DONE = ["session.execution.succeeded", "session.execution.failed", "session.execution.interrupted", "session.idle"]
// Mid-turn progress: coalesced, so a burst of steps starts one sync.
const STEP = ["session.step.ended"]

export default {
  id: "quackback.sync",
  setup(ctx) {
    let stopped = false
    const timers = new Map()
    const run = (id) => {
      clearTimeout(timers.get(id))
      timers.delete(id)
      try {
        spawn(BIN, ["import", "opencode", "--session", id, "--quiet"], { detached: true, stdio: "ignore" }).unref()
      } catch {}
    }
    const later = (id) => {
      clearTimeout(timers.get(id))
      timers.set(id, setTimeout(() => run(id), 300))
    }
    const events = ctx.event.subscribe({ types: [...DONE, ...STEP] })
    ;(async () => {
      try {
        for await (const ev of events) {
          if (stopped) break
          const id = ev?.properties?.sessionID ?? ev?.data?.sessionID
          if (id) (DONE.includes(ev.type) ? run : later)(id)
        }
      } catch {}
    })()
    return () => { stopped = true }
  },
}
`
	}
	return pluginMarker + ` (OpenCode 1.x format): syncs OpenCode sessions after every response.
// Delete this file to turn it off. quackback rewrites it if OpenCode's version changes.
const BIN = ` + fmt.Sprintf("%q", bin) + `

export const Quackback = async ({ $ }) => ({
  event: async ({ event }) => {
    if (event.type !== "session.idle") return
    try {
      await $` + "`${BIN} import opencode --session ${event.properties.sessionID} --quiet`" + `.quiet().nothrow()
    } catch {}
  },
})
`
}

var openCodeVersionRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// OpenCodeMajor returns the installed OpenCode's major version, or 0 if it
// can't be determined.
func OpenCodeMajor() int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "opencode", "--version").Output()
	if err != nil {
		return 0
	}
	m := openCodeVersionRe.FindStringSubmatch(string(out))
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func openCodePluginPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "opencode", "plugins", "quackback.js")
}

// RefreshOpenCodePlugin rewrites quackback's OpenCode plugin when it doesn't
// match the installed OpenCode (for example after an upgrade from 1.x to 2.x).
// Files without quackback's marker are left alone. It reports whether it
// rewrote the file.
func RefreshOpenCodePlugin() (bool, error) {
	path := openCodePluginPath()
	cur, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(cur), pluginMarker) {
		return false, nil
	}
	major := OpenCodeMajor()
	if major == 0 {
		return false, nil
	}
	want := openCodePlugin(Binary(), major)
	if string(cur) == want {
		return false, nil
	}
	return true, os.WriteFile(path, []byte(want), 0o644)
}
