package setup

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// openCodePlugin copies each OpenCode session into quackback when it goes idle
// (after every response), so other sessions can see it right away.
func openCodePlugin(bin string) string {
	return `// Installed by quackback: syncs OpenCode sessions after every response.
// Delete this file to turn it off.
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
