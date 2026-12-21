// Package hooks turns Claude Code hook events into quackback memories.
//
// One command handles every event: `quackback hook claude` reads the hook's
// JSON from stdin and dispatches on hook_event_name. It never fails loudly:
// problems go to ~/.quackback/hook-errors.log and the hook exits 0, so a bug
// here can never block your agent.
package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gfuener/quack-back/internal/capture"
	"github.com/gfuener/quack-back/internal/compact"
	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/format"
	"github.com/gfuener/quack-back/internal/gitinfo"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/store"
	"github.com/gfuener/quack-back/internal/text"
)

const agentName = "claude-code"

// Payload is the subset of Claude Code hook input we use.
type Payload struct {
	HookEventName        string          `json:"hook_event_name"`
	SessionID            string          `json:"session_id"`
	TranscriptPath       string          `json:"transcript_path"`
	Cwd                  string          `json:"cwd"`
	ToolName             string          `json:"tool_name"`
	ToolInput            json.RawMessage `json:"tool_input"`
	Error                string          `json:"error"`
	IsInterrupt          bool            `json:"is_interrupt"`
	Prompt               string          `json:"prompt"`
	Source               string          `json:"source"`
	StopHookActive       bool            `json:"stop_hook_active"`
	LastAssistantMessage string          `json:"last_assistant_message"`
	Reason               string          `json:"reason"`
}

// Run handles one hook invocation and returns what to print on stdout ("" for nothing).
func Run(cfg *config.Config, raw []byte) (string, error) {
	var p Payload
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", fmt.Errorf("bad hook payload: %w", err)
	}
	if p.Cwd == "" {
		p.Cwd, _ = os.Getwd()
	}
	switch p.HookEventName {
	case "UserPromptSubmit":
		syncOwn(cfg, &p, "")
		syncOthers(cfg)
		return onPrompt(cfg, &p)
	case "PostToolUse":
		err := onToolSuccess(cfg, &p)
		syncOwnThrottled(cfg, &p)
		return "", err
	case "PostToolUseFailure":
		err := onToolFailure(cfg, &p)
		syncOwnThrottled(cfg, &p)
		return "", err
	case "SessionStart":
		return onSessionStart(cfg, &p)
	case "Stop":
		if p.StopHookActive {
			return "", nil
		}
		return "", syncOwn(cfg, &p, p.LastAssistantMessage)
	case "SessionEnd":
		err := syncOwn(cfg, &p, "")
		if compact.Due(cfg) {
			spawnMaintain(cfg)
		}
		return "", err
	}
	return "", nil
}

// --- transcript sync --------------------------------------------------------------------

// syncOwn copies new lines of this session's transcript (cheap: new bytes only).
func syncOwn(cfg *config.Config, p *Payload, lastResponse string) error {
	if p.TranscriptPath == "" {
		return nil
	}
	return capture.SyncClaude(cfg, p.TranscriptPath, p.SessionID, p.Cwd, lastResponse)
}

// syncOwnThrottled keeps long turns visible to other sessions without syncing on every tool call.
func syncOwnThrottled(cfg *config.Config, p *Payload) {
	if p.TranscriptPath != "" && !capture.Throttle(cfg, "sync-"+p.SessionID, 10*time.Second) {
		if err := syncOwn(cfg, p, ""); err != nil {
			LogError(cfg, err)
		}
	}
}

// syncOthers pulls in other recently active sessions (other terminals / agents).
func syncOthers(cfg *config.Config) {
	if !capture.Throttle(cfg, "sync-recent", 30*time.Second) {
		if err := capture.SyncRecent(cfg, 2*time.Hour); err != nil {
			LogError(cfg, err)
		}
	}
}

// --- failed commands -------------------------------------------------------------

var exitRe = regexp.MustCompile(`^Exit code (\d+)\s*`)

// Commands that use exit 1 to mean "no match" / "different", not "broken".
var quietFailers = []string{"grep", "egrep", "fgrep", "rg", "ag", "test", "[", "[[", "diff",
	"cmp", "which", "command", "type", "pgrep", "pkill", "false", "git diff", "git grep", "ls"}

func onToolFailure(cfg *config.Config, p *Payload) error {
	if !cfg.Capture.BashErrors || p.ToolName != "Bash" || p.IsInterrupt {
		return nil
	}
	var in struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(p.ToolInput, &in)
	code := -1
	body := p.Error
	if m := exitRe.FindStringSubmatch(body); m != nil {
		code, _ = strconv.Atoi(m[1])
		body = body[len(m[0]):]
	}
	body = strings.TrimSpace(body)
	if body == "" || code == 130 || code == 143 { // nothing to learn / Ctrl-C / SIGTERM
		return nil
	}
	if code == 1 && len(body) < 300 && isQuietFailer(in.Command) {
		return nil
	}
	tags := []string{"bash"}
	if code >= 0 {
		tags = append(tags, "exit:"+strconv.Itoa(code))
	}
	_, err := store.Append(cfg, store.Input{
		Kind: store.KindError, Command: in.Command, ErrorText: body, Tags: tags,
		Agent: agentName, Cwd: p.Cwd, SessionID: p.SessionID,
	})
	return ignoreForgotten(err)
}

// ignoreForgotten: a forgotten session is not an error, just nothing to record.
func ignoreForgotten(err error) error {
	if errors.Is(err, store.ErrForgotten) {
		return nil
	}
	return err
}

func isQuietFailer(cmd string) bool {
	// Judge the last command of a pipeline / && chain: that's whose status we got.
	segs := regexp.MustCompile(`\|\||&&|\||;`).Split(cmd, -1)
	last := strings.TrimSpace(segs[len(segs)-1])
	for _, q := range quietFailers {
		if last == q || strings.HasPrefix(last, q+" ") {
			return true
		}
	}
	return false
}

// --- commits ---------------------------------------------------------------------------

var gitCommitRe = regexp.MustCompile(`\bgit\b[^|;&]*\bcommit\b`)

// onToolSuccess records each git commit an agent makes as a "task" memory: the
// commit message is the best summary of finished work that already exists.
func onToolSuccess(cfg *config.Config, p *Payload) error {
	if !cfg.Capture.Commits || p.ToolName != "Bash" {
		return nil
	}
	var in struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(p.ToolInput, &in)
	if !gitCommitRe.MatchString(in.Command) || strings.Contains(in.Command, "--dry-run") {
		return nil
	}
	c, err := gitinfo.HeadCommit(p.Cwd)
	if err != nil || c == nil || time.Since(c.Time) > 5*time.Minute {
		return nil // not a fresh commit (failed hook, nothing to commit, ...)
	}
	details := strings.TrimSpace(c.Body)
	if details != "" {
		details += "\n"
	}
	details += "commit " + c.Hash
	files := c.Files
	if len(files) > 50 {
		files = files[:50]
	}
	_, err = store.Append(cfg, store.Input{
		ID: "commit-" + c.Hash[:12], Kind: store.KindTask, Summary: c.Subject, Details: details,
		Files: files, Tags: []string{"commit"}, Agent: agentName, Cwd: p.Cwd, SessionID: p.SessionID,
	})
	return ignoreForgotten(err)
}

// --- context injection -------------------------------------------------------------

type hookOutput struct {
	HookSpecificOutput struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

func contextJSON(event, ctx string) string {
	var o hookOutput
	o.HookSpecificOutput.HookEventName = event
	o.HookSpecificOutput.AdditionalContext = text.Trim(ctx, 6000)
	b, _ := json.Marshal(o)
	return string(b)
}

func onPrompt(cfg *config.Config, p *Payload) (string, error) {
	if !cfg.Inject.Enabled {
		return "", nil
	}
	db, err := query.Open(cfg)
	if err != nil {
		return "", err
	}
	defer db.Close()
	repo, _ := gitinfo.Detect(p.Cwd)
	strong, err := PromptContext(cfg, db, p.Prompt, p.SessionID, repo)
	if err != nil || len(strong) == 0 {
		return "", err
	}
	ctx := "quackback: past work that may be relevant to this prompt, from earlier sessions (any agent). " +
		"It may be stale; verify before relying on it. To read the full original context of one, call the " +
		"quackback session_context tool with its id; recall / search_transcripts find more.\n\n" + format.Hits(strong, 200)
	return contextJSON("UserPromptSubmit", ctx), nil
}

// minRareTerms is how many uncommon words (query.RareIDF) a memory must share
// with a prompt before it is suggested. Measured on 259 real prompts with
// TestReplayPrompts: suggestions dropped from 32 prompts, mostly conversational
// false positives ("sure you can set that up"), to 8.
const minRareTerms = 2

// PromptContext picks the past work worth adding to a prompt: none unless the
// match is strong. sessionID is the prompt's own session (never suggested).
func PromptContext(cfg *config.Config, db *query.DB, prompt, sessionID, repo string) ([]query.Hit, error) {
	prompt = strings.TrimSpace(prompt)
	if len(prompt) < 20 || strings.HasPrefix(prompt, "/") {
		return nil, nil
	}
	hits, err := db.Recall(prompt, query.RecallOpts{
		CurrentRepo:  repo,
		Limit:        cfg.Inject.Limit * 3,
		ExcludeKinds: []string{store.KindError},
	})
	if err != nil {
		return nil, err
	}
	var strong []query.Hit
	for _, h := range hits {
		if h.SessionID == sessionID && sessionID != "" {
			continue // already in this session's context
		}
		// A high score alone isn't enough: short prompts are "fully covered" by any
		// memory sharing their few everyday words. Require at least two words that
		// are uncommon across the whole store.
		if h.Score >= cfg.Inject.MinScore && h.Rare >= minRareTerms && h.Outcome != "reverted" {
			strong = append(strong, h)
		}
		if len(strong) >= cfg.Inject.Limit {
			break
		}
	}
	return strong, nil
}

func onSessionStart(cfg *config.Config, p *Payload) (string, error) {
	if !cfg.Inject.Enabled || !cfg.Inject.SessionStart || (p.Source != "" && p.Source != "startup") {
		return "", nil
	}
	repo, _ := gitinfo.Detect(p.Cwd)
	if repo == "" {
		return "", nil
	}
	db, err := query.Open(cfg)
	if err != nil {
		return "", err
	}
	defer db.Close()

	sessions, err := db.Recent(repo, []string{store.KindSession}, 2)
	if err != nil {
		return "", err
	}
	work, err := db.Recent(repo, []string{store.KindTask, store.KindPattern, store.KindDecision,
		store.KindFix, store.KindDeadEnd}, 5)
	if err != nil {
		return "", err
	}
	ins, err := db.Insights(repo, 14, 3)
	if err != nil {
		return "", err
	}
	var unfixed []string
	for _, r := range ins.RecurringErrors {
		if !r.HasFix && r.Count >= 3 {
			unfixed = append(unfixed, fmt.Sprintf("- %d× (sig %s): %s", r.Count, r.ErrorSig, strings.Join(strings.Fields(r.Summary), " ")))
		}
	}
	if len(sessions) == 0 && len(work) == 0 && len(unfixed) == 0 {
		return "", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "quackback: memory from earlier sessions in %s. It may be stale or incomplete; "+
		"verify before relying on it. Use the quackback recall tool to search further.\n", repo)
	if len(sessions) > 0 {
		b.WriteString("\nWhere you left off (latest sessions):\n" + format.Hits(sessions, 500) + "\n")
	}
	if len(work) > 0 {
		b.WriteString("\nRecent work, patterns and decisions:\n" + format.Hits(work, 160) + "\n")
	}
	if len(unfixed) > 0 {
		b.WriteString("\nRecurring errors in the last 14 days with no fix recorded:\n" + strings.Join(unfixed, "\n") + "\n")
	}
	return contextJSON("SessionStart", b.String()), nil
}

// spawnMaintain runs `quackback maintain --if-due` detached (import other agents'
// recent sessions + compaction), so SessionEnd returns at once.
func spawnMaintain(cfg *config.Config) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(exe, "maintain", "--if-due", "--quiet")
	cmd.Env = append(os.Environ(), "QUACKBACK_HOME="+cfg.Home)
	detach(cmd)
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}

// LogError appends a hook failure to hook-errors.log (kept under ~1 MB).
func LogError(cfg *config.Config, err error) {
	path := filepath.Join(cfg.Home, "hook-errors.log")
	if st, serr := os.Stat(path); serr == nil && st.Size() > 1<<20 {
		_ = os.Rename(path, path+".1")
	}
	f, ferr := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if ferr != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %v\n", time.Now().UTC().Format(time.RFC3339), err)
}
