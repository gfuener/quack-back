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

// AgentClaude is the agent name used for Claude Code sessions.
const AgentClaude = "claude-code"

type claudeLine struct {
	Type             string `json:"type"`
	IsMeta           bool   `json:"isMeta"`
	IsSidechain      bool   `json:"isSidechain"`
	IsCompactSummary bool   `json:"isCompactSummary"`
	Timestamp        string `json:"timestamp"`
	Cwd              string `json:"cwd"`
	GitBranch        string `json:"gitBranch"`
	PromptID         string `json:"promptId"`
	AITitle          string `json:"aiTitle"`
	Attachment       struct {
		Type      string `json:"type"`
		Prompt    string `json:"prompt"`
		HumanTurn bool   `json:"humanTurn"`
	} `json:"attachment"`
	Message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// SyncClaude copies new lines of a Claude Code transcript (.jsonl) into quackback.
// cwd is a fallback working directory (the hook's); lastResponse is the Stop
// hook's last_assistant_message ("" when importing).
func SyncClaude(cfg *config.Config, path, sessionID, cwd, lastResponse string) error {
	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	s, err := Open(cfg, AgentClaude, sessionID, path)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}

	// Cursor is "offset:line".
	var offset int64
	var line int
	if parts := strings.SplitN(s.State.Cursor, ":", 2); len(parts) == 2 {
		offset, _ = strconv.ParseInt(parts[0], 10, 64)
		line, _ = strconv.Atoi(parts[1])
	}
	if offset > st.Size() { // file was rewritten: start over
		s.Reset()
		offset, line = 0, 0
	}
	if offset == st.Size() && lastResponse == "" {
		return nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}

	if s.State.Cwd == "" {
		s.State.Cwd = cwd
	}
	toolNames := map[string]string{}
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		b, err := r.ReadBytes('\n')
		if len(b) == 0 || b[len(b)-1] != '\n' {
			break // EOF, or a line still being written: pick it up next time
		}
		offset += int64(len(b))
		line++
		var e claudeLine
		if json.Unmarshal(b, &e) == nil && !e.IsSidechain {
			claudeEntries(s, &e, line, toolNames)
		}
		if err != nil {
			break
		}
	}
	s.State.Cursor = fmt.Sprintf("%d:%d", offset, line)
	return s.Finish(lastResponse)
}

func claudeEntries(s *Session, e *claudeLine, line int, toolNames map[string]string) {
	ts, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
	base := Entry{TS: ts, Cwd: e.Cwd, Branch: e.GitBranch, TurnKey: e.PromptID}
	key := strconv.Itoa(line)

	if e.Type == "ai-title" {
		if e.AITitle == "" || strings.TrimSpace(e.AITitle) == s.State.Title {
			return // Claude Code re-writes the title line every turn; keep changes only
		}
		en := base
		en.Key, en.Role, en.Text = key, RoleTitle, e.AITitle
		s.Add(en)
		return
	}
	// Messages typed while the agent is working arrive as queued_command attachments.
	if e.Type == "attachment" && e.Attachment.Type == "queued_command" && e.Attachment.HumanTurn && e.Attachment.Prompt != "" {
		en := base
		en.Key, en.Role, en.Text, en.FollowUp, en.TurnKey = key, RoleUser, e.Attachment.Prompt, true, ""
		s.Add(en)
		return
	}
	if (e.Type != "user" && e.Type != "assistant") || e.IsMeta {
		return
	}

	var str string
	var blocks []claudeBlock
	if json.Unmarshal(e.Message.Content, &str) != nil {
		_ = json.Unmarshal(e.Message.Content, &blocks)
	}

	if e.Type == "user" {
		if str != "" {
			en := base
			en.Key, en.Text = key, str
			switch {
			case e.IsCompactSummary:
				en.Role = RoleSummary
			case strings.HasPrefix(strings.TrimSpace(str), "<"):
				en.Role = RoleMeta // slash commands, local command output, reminders
			default:
				en.Role = RoleUser
			}
			s.Add(en)
			return
		}
		hasResult := false
		for _, b := range blocks {
			if b.Type == "tool_result" {
				hasResult = true
			}
		}
		for i, b := range blocks {
			en := base
			en.Key = key + ":" + strconv.Itoa(i)
			switch {
			case b.Type == "tool_result":
				en.Role, en.Tool, en.Text, en.IsError = RoleToolResult, toolNames[b.ToolUseID], contentText(b.Content), b.IsError
			case b.Type == "text" && !hasResult && !e.IsCompactSummary:
				en.Role, en.Text = RoleUser, b.Text
			case b.Type == "text" && e.IsCompactSummary:
				en.Role, en.Text = RoleSummary, b.Text
			default:
				continue
			}
			s.Add(en)
		}
		return
	}

	for i, b := range blocks {
		en := base
		en.TurnKey = ""
		en.Key = key + ":" + strconv.Itoa(i)
		switch b.Type {
		case "text":
			en.Role, en.Text = RoleAssistant, b.Text
		case "tool_use":
			toolNames[b.ID] = b.Name
			en.Role, en.Tool, en.Text = RoleToolUse, b.Name, string(b.Input)
			var in struct {
				FilePath     string `json:"file_path"`
				NotebookPath string `json:"notebook_path"`
				Command      string `json:"command"`
			}
			_ = json.Unmarshal(b.Input, &in)
			if editTools[b.Name] {
				en.File = in.FilePath
				if en.File == "" {
					en.File = in.NotebookPath
				}
			}
			if shellTools[b.Name] {
				en.Command = in.Command
			}
		default:
			continue // thinking blocks etc.
		}
		s.Add(en)
	}
}

// contentText flattens tool_result content (a string, or a list of text blocks).
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var out []string
		for _, p := range parts {
			if p.Type == "text" {
				out = append(out, p.Text)
			} else if p.Type != "" {
				out = append(out, "["+p.Type+"]")
			}
		}
		return strings.Join(out, "\n")
	}
	return string(raw)
}

// ImportClaude syncs every Claude Code transcript modified in the last `days` days.
func ImportClaude(cfg *config.Config, days int) (int, error) {
	files, _ := filepath.Glob(filepath.Join(cfg.Sources.ClaudeProjects(), "*", "*.jsonl"))
	cutoff := time.Now().AddDate(0, 0, -days)
	n := 0
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil || (days > 0 && st.ModTime().Before(cutoff)) {
			continue
		}
		if err := SyncClaude(cfg, f, "", "", ""); err != nil {
			return n, fmt.Errorf("%s: %w", f, err)
		}
		n++
	}
	return n, nil
}
