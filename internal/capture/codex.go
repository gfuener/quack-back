package capture

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gfuener/quack-back/internal/config"
)

// AgentCodex is the agent name used for Codex CLI sessions.
const AgentCodex = "codex"

// Codex support is EXPERIMENTAL: it follows the documented rollout format
// (~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl) but has seen little real data.

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexPayload struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Cwd       string          `json:"cwd"`
	Role      string          `json:"role"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	CallID    string          `json:"call_id"`
	Output    json.RawMessage `json:"output"`
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Git struct {
		Branch string `json:"branch"`
	} `json:"git"`
}

// SyncCodex copies new lines of a Codex rollout file into quackback.
func SyncCodex(cfg *config.Config, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	// The session id is in the first line (session_meta); fall back to the file name.
	sessionID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if first, err := bufio.NewReader(f).ReadBytes('\n'); err == nil {
		var l codexLine
		var p codexPayload
		if json.Unmarshal(first, &l) == nil && l.Type == "session_meta" && json.Unmarshal(l.Payload, &p) == nil && p.ID != "" {
			sessionID = p.ID
		}
	}
	s, err := Open(cfg, AgentCodex, sessionID, path)
	if err != nil {
		return err
	}
	st, _ := f.Stat()
	var offset int64
	var line int
	if parts := strings.SplitN(s.State.Cursor, ":", 2); len(parts) == 2 {
		offset, _ = strconv.ParseInt(parts[0], 10, 64)
		line, _ = strconv.Atoi(parts[1])
	}
	if offset > st.Size() {
		s.Reset()
		offset, line = 0, 0
	}
	if offset == st.Size() {
		return nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	tools := map[string]string{}
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		b, err := r.ReadBytes('\n')
		if len(b) == 0 || b[len(b)-1] != '\n' {
			break
		}
		offset += int64(len(b))
		line++
		var l codexLine
		var p codexPayload
		if json.Unmarshal(b, &l) == nil && json.Unmarshal(l.Payload, &p) == nil {
			codexEntry(s, &l, &p, line, tools)
		}
		if err != nil {
			break
		}
	}
	s.State.Cursor = fmt.Sprintf("%d:%d", offset, line)
	return s.Finish("")
}

func codexEntry(s *Session, l *codexLine, p *codexPayload, line int, tools map[string]string) {
	ts, _ := time.Parse(time.RFC3339Nano, l.Timestamp)
	e := Entry{Key: strconv.Itoa(line), TS: ts}
	switch {
	case l.Type == "session_meta":
		e.Cwd, e.Branch = p.Cwd, p.Git.Branch
		e.Role, e.Text = RoleMeta, "session started in "+p.Cwd
	case l.Type == "turn_context" && p.Cwd != "":
		s.State.Cwd = p.Cwd
		return
	case l.Type != "response_item":
		return
	case p.Type == "message":
		var parts []string
		for _, c := range p.Content {
			if c.Text != "" {
				parts = append(parts, c.Text)
			}
		}
		e.Text = strings.Join(parts, "\n")
		switch {
		case p.Role == "assistant":
			e.Role = RoleAssistant
		case p.Role == "user" && !strings.HasPrefix(strings.TrimSpace(e.Text), "<"):
			e.Role = RoleUser
		default:
			e.Role = RoleMeta // environment context, AGENTS.md, developer messages
		}
	case p.Type == "function_call" || p.Type == "custom_tool_call" || p.Type == "local_shell_call":
		tools[p.CallID] = p.Name
		e.Role, e.Tool = RoleToolUse, p.Name
		e.Text = p.Arguments
		if e.Text == "" {
			e.Text = p.Input
		}
		var in struct {
			Command any `json:"command"`
		}
		_ = json.Unmarshal([]byte(p.Arguments), &in)
		switch c := in.Command.(type) {
		case string:
			e.Command = c
		case []any:
			if len(c) > 0 {
				e.Command = fmt.Sprint(c[len(c)-1]) // ["bash", "-lc", "<cmd>"]
			}
		}
		if p.Name == "apply_patch" {
			for _, ln := range strings.Split(e.Text, "\n") {
				for _, pre := range []string{"*** Update File: ", "*** Add File: "} {
					if strings.HasPrefix(ln, pre) && e.File == "" {
						e.File = strings.TrimSpace(strings.TrimPrefix(ln, pre))
					}
				}
			}
		}
	case p.Type == "function_call_output" || p.Type == "custom_tool_call_output":
		e.Role, e.Tool = RoleToolResult, tools[p.CallID]
		out := rawText(p.Output)
		var wrapped struct {
			Output   string `json:"output"`
			Metadata struct {
				ExitCode int `json:"exit_code"`
			} `json:"metadata"`
		}
		if json.Unmarshal([]byte(out), &wrapped) == nil && wrapped.Output != "" {
			out = wrapped.Output
			e.IsError = wrapped.Metadata.ExitCode != 0
		}
		e.Text = out
	default:
		return
	}
	s.Add(e)
}

// ImportCodex syncs Codex rollout files modified in the last `days` days.
func ImportCodex(cfg *config.Config, days int) (int, error) {
	root := cfg.Sources.CodexSessions()
	cutoff := time.Now().AddDate(0, 0, -days)
	n := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "rollout-") || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		if info, err := d.Info(); err != nil || (days > 0 && info.ModTime().Before(cutoff)) {
			return nil
		}
		if err := SyncCodex(cfg, path); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		n++
		return nil
	})
	if os.IsNotExist(err) {
		return 0, nil
	}
	return n, err
}
