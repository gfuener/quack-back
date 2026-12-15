// Package capture copies agent transcripts into quackback, whatever the agent.
//
// Each agent-specific reader (Claude Code, OpenCode, Codex) turns its native
// session format into a stream of normalized Entries. A Session aggregator then
//
//   - appends every entry, redacted, to the raw transcript store
//     (~/.quackback/transcripts/YYYY-MM-DD/<agent>-<session>.jsonl), and
//   - maintains small index memories in the event store: one "turn" event per
//     prompt (prompt, final response, files, commands) and one "session" event
//     (title, prompts, files, where it ended, transcript pointer).
//
// Readers are incremental: per-session state remembers how far they got
// (a byte offset, a timestamp...), so syncing after every turn is cheap and
// re-running an import never duplicates anything (ids are stable, latest wins).
package capture

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/gitinfo"
	"github.com/gfuener/quack-back/internal/store"
	"github.com/gfuener/quack-back/internal/text"
)

// Roles of transcript entries.
const (
	RoleUser       = "user"        // a prompt typed by the person
	RoleAssistant  = "assistant"   // model text
	RoleToolUse    = "tool_use"    // a tool call (Text = input JSON)
	RoleToolResult = "tool_result" // a tool's output
	RoleSummary    = "summary"     // the agent's own compaction summary
	RoleTitle      = "title"       // the agent's session title
	RoleMeta       = "meta"        // slash commands, system wrappers, etc.
)

// Entry is one normalized transcript item.
type Entry struct {
	Key      string // unique and stable within the session (line:block, part id, ...)
	TS       time.Time
	Role     string
	Text     string
	Tool     string
	IsError  bool
	TurnKey  string // optional: the source's own turn id (Claude promptId, OpenCode user message id)
	FollowUp bool   // a user message sent mid-turn: belongs to the current turn, doesn't start one
	File     string // set for file-editing tool calls
	Command  string // set for shell tool calls
	Cwd      string // optional: updates the session's working dir
	Branch   string // optional
}

// Record is one line of the raw transcript store.
type Record struct {
	ID        string `json:"id"`
	TS        string `json:"ts"`
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	TurnID    string `json:"turn_id,omitempty"`
	Repo      string `json:"repo,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Role      string `json:"role"`
	Tool      string `json:"tool,omitempty"`
	Text      string `json:"text"`
	IsError   bool   `json:"is_error,omitempty"`
}

// TurnState accumulates one prompt and what followed it.
type TurnState struct {
	ID        string   `json:"id"`
	Prompt    string   `json:"prompt"`
	Start     string   `json:"start"`
	Last      string   `json:"last"`
	LastText  string   `json:"last_text"`
	Files     []string `json:"files,omitempty"`
	Commands  []string `json:"commands,omitempty"`
	Errors    int      `json:"errors,omitempty"`
	FollowUps []string `json:"follow_ups,omitempty"`
}

// State is persisted per session between syncs.
type State struct {
	Agent      string     `json:"agent"`
	SessionID  string     `json:"session_id"`
	Source     string     `json:"source"` // transcript path / db path
	Cursor     string     `json:"cursor"` // reader-specific position
	Cwd        string     `json:"cwd"`
	Repo       string     `json:"repo"`
	Branch     string     `json:"branch"`
	Title      string     `json:"title"`
	First      string     `json:"first_prompt"`
	Prompts    int        `json:"prompts"`
	Asks       []string   `json:"asks,omitempty"`
	Files      []string   `json:"files,omitempty"`
	Commands   int        `json:"commands"`
	ToolErrors int        `json:"tool_errors"`
	Compact    string     `json:"compact_summary,omitempty"`
	LastText   string     `json:"last_text"`
	FirstTS    string     `json:"first_ts"`
	LastTS     string     `json:"last_ts"`
	Turn       *TurnState `json:"turn,omitempty"`
	// Seen: items already copied that are newer than Cursor (OpenCode), so an
	// overlapping re-read never processes them twice.
	Seen map[string]int64 `json:"seen,omitempty"`
}

// Session aggregates entries for one agent session.
type Session struct {
	cfg     *config.Config
	red     *text.Redactor
	State   State
	records []Record
	touched []TurnState
	skip    bool // forgotten session: read past it, store nothing
}

var editTools = map[string]bool{
	"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true, // Claude Code
	"edit": true, "write": true, "patch": true, "multiedit": true, // OpenCode
	"apply_patch": true, // Codex
}

var shellTools = map[string]bool{"Bash": true, "bash": true, "shell": true, "local_shell": true, "exec_command": true}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

func statePath(cfg *config.Config, agent, session string) string {
	return filepath.Join(cfg.Home, "state", agent, unsafeName.ReplaceAllString(session, "_")+".json")
}

// Open loads (or starts) the aggregation state for a session.
func Open(cfg *config.Config, agent, sessionID, source string) (*Session, error) {
	red, err := text.NewRedactor(cfg.RedactPatterns)
	if err != nil {
		return nil, err
	}
	s := &Session{cfg: cfg, red: red, State: State{Agent: agent, SessionID: sessionID, Source: source},
		skip: store.IsForgotten(cfg, sessionID)}
	if b, err := os.ReadFile(statePath(cfg, agent, sessionID)); err == nil {
		_ = json.Unmarshal(b, &s.State)
		s.State.Source = source
	}
	return s, nil
}

// Reset forgets progress (e.g. the source file was rewritten).
func (s *Session) Reset() {
	s.State = State{Agent: s.State.Agent, SessionID: s.State.SessionID, Source: s.State.Source}
}

// Add processes one entry.
func (s *Session) Add(e Entry) {
	if s.skip {
		return
	}
	st := &s.State
	ts := e.TS.UTC().Format(store.TimeFormat)
	if e.TS.IsZero() {
		ts = st.LastTS
		if ts == "" {
			ts = time.Now().UTC().Format(store.TimeFormat)
		}
	}
	if st.FirstTS == "" || ts < st.FirstTS {
		st.FirstTS = ts
	}
	if ts > st.LastTS {
		st.LastTS = ts
	}
	if e.Cwd != "" && st.Cwd == "" {
		st.Cwd = e.Cwd
	}
	if e.Branch != "" {
		st.Branch = e.Branch
	}
	if st.Repo == "" && st.Cwd != "" {
		st.Repo, _ = gitinfo.Detect(st.Cwd)
		if st.Repo == "" {
			st.Repo = filepath.Base(st.Cwd)
		}
	}

	switch e.Role {
	case RoleUser:
		prompt := strings.TrimSpace(e.Text)
		if prompt == "" {
			return
		}
		if e.FollowUp && st.Turn != nil {
			st.Prompts++
			if len(st.Turn.FollowUps) < 40 {
				st.Turn.FollowUps = append(st.Turn.FollowUps, text.Trim(prompt, 600))
			}
			if len(st.Asks) < 40 {
				st.Asks = append(st.Asks, text.FirstLine(s.red.Redact(prompt), 160))
			}
			break
		}
		if st.Turn != nil {
			s.touched = append(s.touched, *st.Turn)
		}
		id := e.TurnKey
		if id == "" {
			id = st.SessionID + "-" + e.Key
		}
		st.Turn = &TurnState{ID: id, Prompt: prompt, Start: ts}
		st.Prompts++
		if st.First == "" {
			st.First = prompt
		}
		if len(st.Asks) < 40 {
			st.Asks = append(st.Asks, text.FirstLine(s.red.Redact(prompt), 160))
		}
	case RoleAssistant:
		if t := strings.TrimSpace(e.Text); t != "" {
			st.LastText = t
			if st.Turn != nil {
				st.Turn.LastText = t
			}
		}
	case RoleToolUse:
		if e.File != "" {
			f := s.relPath(e.File)
			if !slices.Contains(st.Files, f) && len(st.Files) < 200 {
				st.Files = append(st.Files, f)
			}
			if st.Turn != nil && !slices.Contains(st.Turn.Files, f) {
				st.Turn.Files = append(st.Turn.Files, f)
			}
		}
		if e.Command != "" {
			st.Commands++
			if st.Turn != nil && len(st.Turn.Commands) < 30 {
				st.Turn.Commands = append(st.Turn.Commands, text.FirstLine(s.red.Redact(e.Command), 200))
			}
		}
	case RoleToolResult:
		if e.IsError {
			st.ToolErrors++
			if st.Turn != nil {
				st.Turn.Errors++
			}
		}
	case RoleSummary:
		st.Compact = e.Text
	case RoleTitle:
		st.Title = strings.TrimSpace(e.Text)
	}
	if st.Turn != nil && ts > st.Turn.Last {
		st.Turn.Last = ts
	}

	if !s.cfg.Capture.Transcripts {
		return
	}
	limit := s.cfg.Capture.MaxToolOutputChars
	body := e.Text
	if limit > 0 && (e.Role == RoleToolResult || e.Role == RoleToolUse) {
		body = text.Trim(body, limit)
	}
	turn := ""
	if st.Turn != nil && e.Role != RoleTitle {
		turn = st.Turn.ID
	}
	s.records = append(s.records, Record{
		ID: st.Agent + ":" + st.SessionID + ":" + e.Key, TS: ts, Agent: st.Agent, SessionID: st.SessionID,
		TurnID: turn, Repo: st.Repo, Cwd: st.Cwd, Role: e.Role, Tool: e.Tool, Text: s.red.Redact(body),
		IsError: e.IsError,
	})
}

func (s *Session) relPath(p string) string {
	if s.State.Cwd != "" && filepath.IsAbs(p) {
		if rel, err := filepath.Rel(s.State.Cwd, p); err == nil && !strings.HasPrefix(rel, "..") {
			return rel
		}
	}
	return p
}

// Finish writes transcript records and index events, then saves state.
// lastResponse (optional) fills in the final reply when the source lags behind.
func (s *Session) Finish(lastResponse string) error {
	if s.skip { // keep only the read position, so the source isn't re-read every sync
		s.records, s.touched = nil, nil
		return s.save()
	}
	st := &s.State
	if lastResponse = strings.TrimSpace(lastResponse); lastResponse != "" {
		st.LastText = lastResponse
		if st.Turn != nil {
			st.Turn.LastText = lastResponse
		}
	}
	if err := s.writeRecords(); err != nil {
		return err
	}
	if st.Turn != nil {
		s.touched = append(s.touched, *st.Turn)
	}
	if s.cfg.Capture.Sessions {
		for _, t := range s.touched {
			if err := s.writeTurn(t); err != nil {
				return err
			}
		}
		if len(s.touched) > 0 || st.Title != "" {
			if err := s.writeSession(); err != nil {
				return err
			}
		}
	}
	s.touched = nil
	return s.save()
}

func (s *Session) writeRecords() error {
	if len(s.records) == 0 {
		return nil
	}
	byDay := map[string][]Record{}
	for _, r := range s.records {
		byDay[r.TS[:10]] = append(byDay[r.TS[:10]], r)
	}
	name := unsafeName.ReplaceAllString(s.State.Agent+"-"+s.State.SessionID, "_") + ".jsonl"
	for day, recs := range byDay {
		dir := filepath.Join(s.cfg.TranscriptsDir(), day)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		var buf []byte
		for _, r := range recs {
			b, _ := json.Marshal(r)
			buf = append(append(buf, b...), '\n')
		}
		_, err = f.Write(buf)
		f.Close()
		if err != nil {
			return err
		}
	}
	s.records = nil
	return nil
}

func parseTS(ts string) time.Time {
	t, err := time.Parse(store.TimeFormat, ts)
	if err != nil {
		return time.Now()
	}
	return t
}

func (s *Session) writeTurn(t TurnState) error {
	st := &s.State
	var d strings.Builder
	if t.LastText != "" {
		d.WriteString("Response: " + text.Trim(t.LastText, 2500))
	}
	if len(t.FollowUps) > 0 {
		d.WriteString("\nFollow-ups during the turn: " + strings.Join(t.FollowUps, " | "))
	}
	if len(t.Commands) > 0 {
		d.WriteString("\nCommands: " + strings.Join(t.Commands, " ; "))
	}
	if t.Errors > 0 {
		fmt.Fprintf(&d, "\n%d tool errors", t.Errors)
	}
	_, err := store.Append(s.cfg, store.Input{
		ID: "turn-" + t.ID, Kind: store.KindTurn, Summary: text.Trim(t.Prompt, 600), Details: d.String(),
		Files: t.Files, Agent: st.Agent, Repo: st.Repo, Branch: st.Branch, Cwd: st.Cwd,
		SessionID: st.SessionID, Now: parseTS(t.Last),
	})
	return err
}

func (s *Session) writeSession() error {
	st := &s.State
	summary := st.Title
	if summary == "" {
		summary = text.FirstLine(st.First, 200)
	}
	if summary == "" {
		summary = st.Agent + " session"
	}
	var d strings.Builder
	fmt.Fprintf(&d, "%d prompts · %d files edited · %d commands · %d tool errors", st.Prompts, len(st.Files), st.Commands, st.ToolErrors)
	if st.Title != "" && st.First != "" {
		d.WriteString("\nFirst prompt: " + text.FirstLine(st.First, 300))
	}
	if len(st.Asks) > 1 {
		asks := st.Asks[1:]
		if len(asks) > 10 {
			asks = append(append(slices.Clone(asks[:5]), "…"), asks[len(asks)-4:]...)
		}
		d.WriteString("\nAlso asked: " + strings.Join(asks, " | "))
	}
	if st.Compact != "" {
		d.WriteString("\nAgent's compaction summary: " + text.Trim(st.Compact, 2000))
	}
	if st.LastText != "" {
		d.WriteString("\nWhere it ended: " + text.Trim(st.LastText, 1500))
	}
	if st.Source != "" {
		d.WriteString("\nSource: " + st.Source)
	}
	files := st.Files
	if len(files) > 50 {
		files = files[:50]
	}
	_, err := store.Append(s.cfg, store.Input{
		ID: "sess-" + st.SessionID, Kind: store.KindSession, Summary: summary, Details: d.String(),
		Files: files, Agent: st.Agent, Repo: st.Repo, Branch: st.Branch, Cwd: st.Cwd,
		SessionID: st.SessionID, Now: parseTS(st.LastTS),
	})
	return err
}

func (s *Session) save() error {
	path := statePath(s.cfg, s.State.Agent, s.State.SessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(s.State)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
