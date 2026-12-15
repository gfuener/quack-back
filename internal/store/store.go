// Package store appends events to per-session JSONL files.
//
// Layout:
//
//	~/.quackback/events/YYYY-MM-DD/<session>.jsonl   raw, append-only, one file per writer
//	~/.quackback/archive/events-YYYY-MM.parquet      compacted history
//
// Every writer appends to its own file, so any number of agents can record at
// the same time without a database lock. DuckDB reads both layers at query time.
package store

import (
	"crypto/rand"
	"encoding/hex"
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
	"github.com/gfuener/quack-back/internal/text"
)

// Kinds of events.
const (
	KindError    = "error"    // a failed command / error seen
	KindFix      = "fix"      // what solved a problem
	KindDeadEnd  = "dead_end" // an approach that did NOT work (and why)
	KindDecision = "decision" // a design / tooling decision and its reasoning
	KindTask     = "task"     // a unit of work completed (also: every git commit an agent makes)
	KindPattern  = "pattern"  // a reusable approach / convention: "how we do X here"
	KindNote     = "note"     // anything else worth remembering
	KindSession  = "session"  // one per agent session: title, prompts, files, where it ended
	KindTurn     = "turn"     // one per prompt: the prompt, final response, files, commands
	KindOutcome  = "outcome"  // marks the outcome of an earlier event (see Ref)
)

var (
	Kinds    = []string{KindSession, KindTurn, KindTask, KindPattern, KindDecision, KindFix, KindDeadEnd, KindNote, KindError, KindOutcome}
	Outcomes = []string{"worked", "partial", "reverted", "unknown"}
)

// TimeFormat is fixed-width so timestamps sort lexically.
const TimeFormat = "2006-01-02T15:04:05.000000Z"

// Event is one line of a JSONL file. Field names are the on-disk schema.
type Event struct {
	ID          string   `json:"id"`
	TS          string   `json:"ts"`
	Agent       string   `json:"agent,omitempty"`
	Repo        string   `json:"repo,omitempty"`
	Branch      string   `json:"branch,omitempty"`
	Cwd         string   `json:"cwd,omitempty"`
	SessionID   string   `json:"session_id,omitempty"`
	Kind        string   `json:"kind"`
	Summary     string   `json:"summary"`
	Details     string   `json:"details,omitempty"`
	Command     string   `json:"command,omitempty"`
	Files       []string `json:"files,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	ErrorSig    string   `json:"error_sig,omitempty"`
	Outcome     string   `json:"outcome,omitempty"`
	Ref         string   `json:"ref,omitempty"`
	Occurrences int      `json:"occurrences,omitempty"`
}

// Input is what callers provide; Append fills in the rest.
type Input struct {
	ID        string // optional: re-using an ID replaces the earlier event (latest wins)
	Kind      string
	Summary   string
	Details   string
	Command   string
	ErrorText string // raw error output; produces ErrorSig (and Summary if empty)
	Files     []string
	Tags      []string
	Outcome   string
	Ref       string
	Agent     string
	Repo      string
	Branch    string
	Cwd       string
	SessionID string
	Now       time.Time // for tests
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// NewID returns a random 16-hex-char id.
func NewID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// AgentFromEnv is $QUACKBACK_AGENT or "unknown".
func AgentFromEnv() string {
	if a := os.Getenv("QUACKBACK_AGENT"); a != "" {
		return a
	}
	return "unknown"
}

// ErrForgotten is returned when an event belongs to a forgotten session.
var ErrForgotten = fmt.Errorf("session was forgotten (quackback forget); not recording")

// Append validates, redacts and writes one event.
func Append(cfg *config.Config, in Input) (*Event, error) {
	if IsForgotten(cfg, in.SessionID) {
		return nil, ErrForgotten
	}
	if !slices.Contains(Kinds, in.Kind) {
		return nil, fmt.Errorf("unknown kind %q (want one of %s)", in.Kind, strings.Join(Kinds, ", "))
	}
	if in.Outcome == "" {
		in.Outcome = "unknown"
	}
	if !slices.Contains(Outcomes, in.Outcome) {
		return nil, fmt.Errorf("unknown outcome %q (want one of %s)", in.Outcome, strings.Join(Outcomes, ", "))
	}
	red, err := text.NewRedactor(cfg.RedactPatterns)
	if err != nil {
		return nil, fmt.Errorf("bad redact_patterns in config: %w", err)
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if in.Cwd == "" {
		in.Cwd, _ = os.Getwd()
	}
	if in.Repo == "" || in.Branch == "" {
		r, b := gitinfo.Detect(in.Cwd)
		if in.Repo == "" {
			in.Repo = r
		}
		if in.Branch == "" {
			in.Branch = b
		}
	}
	if in.Agent == "" {
		in.Agent = AgentFromEnv()
	}
	if in.ID == "" {
		in.ID = NewID()
	}

	ev := &Event{
		ID: in.ID, TS: now.Format(TimeFormat), Agent: in.Agent, Repo: in.Repo, Branch: in.Branch,
		Cwd: in.Cwd, SessionID: in.SessionID, Kind: in.Kind, Outcome: in.Outcome, Ref: in.Ref,
		Files: cleanList(in.Files), Tags: cleanList(in.Tags),
	}
	if in.ErrorText != "" {
		norm, sig := text.ErrorSignature(red.Redact(in.ErrorText))
		ev.ErrorSig = sig
		if in.Summary == "" {
			in.Summary = text.FirstLine(red.Redact(text.PickErrorLine(in.ErrorText)), 300)
			if in.Summary == "" {
				in.Summary = norm
			}
		}
		if in.Details == "" {
			in.Details = in.ErrorText
		}
	}
	if strings.TrimSpace(in.Summary) == "" {
		return nil, fmt.Errorf("summary is required")
	}
	ev.Summary = text.Trim(red.Redact(strings.TrimSpace(in.Summary)), 500)
	ev.Details = text.Trim(red.Redact(in.Details), cfg.MaxDetailsChars)
	ev.Command = text.Trim(red.Redact(in.Command), 1000)

	writer := in.SessionID
	if writer == "" {
		writer = fmt.Sprintf("pid-%d", os.Getpid())
	}
	dir := filepath.Join(cfg.EventsDir(), now.Format("2006-01-02"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, unsafeName.ReplaceAllString(writer, "_")+".jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return nil, err
	}
	return ev, nil
}

func cleanList(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// SplitList splits "a, b,c" into ["a","b","c"].
func SplitList(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return cleanList(strings.Split(s, ","))
}

// ForgottenDir holds one marker file per session removed with `quackback forget`.
func ForgottenDir(cfg *config.Config) string { return filepath.Join(cfg.Home, "forgotten") }

// IsForgotten reports whether a session was forgotten: nothing from it is stored again.
func IsForgotten(cfg *config.Config, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(ForgottenDir(cfg), unsafeName.ReplaceAllString(sessionID, "_")))
	return err == nil
}

// MarkForgotten records that a session must never be captured again.
func MarkForgotten(cfg *config.Config, sessionID string) error {
	if err := os.MkdirAll(ForgottenDir(cfg), 0o700); err != nil {
		return err
	}
	path := filepath.Join(ForgottenDir(cfg), unsafeName.ReplaceAllString(sessionID, "_"))
	return os.WriteFile(path, []byte(sessionID+"\n"), 0o600)
}
