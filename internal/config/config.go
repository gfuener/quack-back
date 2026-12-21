// Package config loads ~/.quackback/config.toml (override the directory with QUACKBACK_HOME).
package config

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// DefaultTOML is written to config.toml on first run.
const DefaultTOML = `# quackback configuration

# Two kinds of data are stored:
#   transcripts: everything said and done in agent sessions (prompts, responses,
#                tool calls and their output), copied from each agent
#   memories:    a small index over them (sessions, turns, commits, patterns,
#                decisions, fixes, dead ends, errors) that recall searches
#
# Both are append-only JSONL. After raw_days they are compacted into monthly
# Parquet files (repeated errors collapse into one row with a count).
raw_days = 30

# Memories are kept this many days in total, then deleted.
archive_days = 365

# Transcripts are bigger, so they get their own (shorter) retention.
transcript_days = 180

# Housekeeping (compaction + pruning) runs in the background at most this
# often. It never affects freshness: new data is searchable immediately.
compact_every_hours = 24

# Default number of results returned by recall.
recall_limit = 5

# Long text fields are trimmed to this many characters (head + tail kept).
max_details_chars = 4000

# Extra regexes (RE2 syntax) whose matches are replaced with <redacted> before
# anything is written to disk. Built-in patterns already cover common API keys.
redact_patterns = []

[capture]
transcripts = true             # copy full session transcripts (redacted)
max_tool_output_chars = 8000   # cap per tool call / tool output; 0 = no cap
commits = true       # record each git commit an agent makes as a task (Claude Code PostToolUse hook)
bash_errors = true   # record failed shell commands (Claude Code PostToolUseFailure hook)
sessions = true      # record a one-line summary per session (Stop / SessionEnd hooks)

[inject]
# On every prompt (Claude Code UserPromptSubmit hook), look for strongly
# matching past sessions / work / patterns / decisions and add them as context.
enabled = true
min_score = 2.1
limit = 3
# On session startup (SessionStart hook), show where you left off in this repo:
# latest sessions, recent work / patterns / decisions, recurring unfixed errors.
session_start = true

[search]
# Semantic search (off by default): also find memories by meaning, not just by
# shared words ("my ad network can't verify the file" finds the app-ads.txt
# session). Runs fully on this machine with a small embedding model, downloaded
# once from Hugging Face into ~/.quackback/models (~130 MB). Run
# "quackback embed" after turning it on.
semantic = false
model = "BAAI/bge-small-en-v1.5"   # or sentence-transformers/all-MiniLM-L6-v2 (smaller, faster)

# Where each agent keeps its sessions (defaults shown).
[sources]
claude_projects = "~/.claude/projects"
opencode_db = "~/.local/share/opencode/opencode.db"
codex_sessions = "~/.codex/sessions"
`

type Capture struct {
	Transcripts        bool `toml:"transcripts"`
	MaxToolOutputChars int  `toml:"max_tool_output_chars"`
	Commits            bool `toml:"commits"`
	BashErrors         bool `toml:"bash_errors"`
	Sessions           bool `toml:"sessions"`
}

type Inject struct {
	Enabled      bool    `toml:"enabled"`
	MinScore     float64 `toml:"min_score"`
	Limit        int     `toml:"limit"`
	SessionStart bool    `toml:"session_start"`
}

type Search struct {
	Semantic bool   `toml:"semantic"`
	Model    string `toml:"model"`
}

// DefaultModel is the embedding model used when search.model is empty.
const DefaultModel = "BAAI/bge-small-en-v1.5"

type Config struct {
	Home            string   `toml:"-"`
	RawDays         int      `toml:"raw_days"`
	ArchiveDays     int      `toml:"archive_days"`
	TranscriptDays  int      `toml:"transcript_days"`
	CompactEvery    int      `toml:"compact_every_hours"`
	RecallLimit     int      `toml:"recall_limit"`
	MaxDetailsChars int      `toml:"max_details_chars"`
	RedactPatterns  []string `toml:"redact_patterns"`
	Capture         Capture  `toml:"capture"`
	Inject          Inject   `toml:"inject"`
	Search          Search   `toml:"search"`
	Sources         Sources  `toml:"sources"`
}

// Sources says where each agent stores its sessions.
type Sources struct {
	ClaudeProjectsDir string `toml:"claude_projects"`
	OpenCodeDBPath    string `toml:"opencode_db"`
	CodexSessionsDir  string `toml:"codex_sessions"`
}

func expand(p, def string) string {
	if p == "" {
		p = def
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	return p
}

func (s Sources) ClaudeProjects() string { return expand(s.ClaudeProjectsDir, "~/.claude/projects") }
func (s Sources) OpenCodeDB() string {
	return expand(s.OpenCodeDBPath, "~/.local/share/opencode/opencode.db")
}
func (s Sources) CodexSessions() string { return expand(s.CodexSessionsDir, "~/.codex/sessions") }

func Defaults(home string) *Config {
	return &Config{
		Home:            home,
		RawDays:         30,
		ArchiveDays:     365,
		TranscriptDays:  180,
		CompactEvery:    24,
		RecallLimit:     5,
		MaxDetailsChars: 4000,
		Capture:         Capture{Transcripts: true, MaxToolOutputChars: 8000, Commits: true, BashErrors: true, Sessions: true},
		Inject:          Inject{Enabled: true, MinScore: 2.1, Limit: 3, SessionStart: true},
		Search:          Search{Model: DefaultModel},
	}
}

func (c *Config) EventsDir() string      { return filepath.Join(c.Home, "events") }
func (c *Config) ArchiveDir() string     { return filepath.Join(c.Home, "archive") }
func (c *Config) ModelsDir() string      { return filepath.Join(c.Home, "models") }
func (c *Config) EmbeddingsDir() string  { return filepath.Join(c.Home, "embeddings") }
func (c *Config) TranscriptsDir() string { return filepath.Join(c.Home, "transcripts") }
func (c *Config) Path() string           { return filepath.Join(c.Home, "config.toml") }

// DefaultHome is $QUACKBACK_HOME or ~/.quackback.
func DefaultHome() string {
	if h := os.Getenv("QUACKBACK_HOME"); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".quackback"
	}
	return filepath.Join(home, ".quackback")
}

// Load reads the config (creating the directory layout and a default config on first use).
func Load(home string) (*Config, error) {
	if home == "" {
		home = DefaultHome()
	}
	cfg := Defaults(home)
	for _, d := range []string{cfg.Home, cfg.EventsDir(), cfg.ArchiveDir(), cfg.TranscriptsDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	if _, err := os.Stat(cfg.Path()); os.IsNotExist(err) {
		if err := os.WriteFile(cfg.Path(), []byte(DefaultTOML), 0o600); err != nil {
			return nil, err
		}
	}
	if _, err := toml.DecodeFile(cfg.Path(), cfg); err != nil {
		return nil, err
	}
	cfg.Home = home
	if cfg.RecallLimit <= 0 {
		cfg.RecallLimit = 5
	}
	if cfg.MaxDetailsChars <= 0 {
		cfg.MaxDetailsChars = 4000
	}
	if cfg.Inject.Limit <= 0 {
		cfg.Inject.Limit = 3
	}
	return cfg, nil
}
