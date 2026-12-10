package capture

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gfuener/quack-back/internal/config"
)

// ImportAll imports every agent's sessions from the last `days` days.
// Missing agents are skipped silently; other problems are collected.
func ImportAll(cfg *config.Config, days int) (map[string]int, error) {
	out := map[string]int{}
	var errs []error
	if n, err := ImportClaude(cfg, days); err != nil {
		errs = append(errs, fmt.Errorf("claude: %w", err))
	} else {
		out[AgentClaude] = n
	}
	if _, err := os.Stat(cfg.Sources.OpenCodeDB()); err == nil {
		if n, err := ImportOpenCode(cfg, days, ""); err != nil {
			errs = append(errs, fmt.Errorf("opencode: %w", err))
		} else {
			out[AgentOpenCode] = n
		}
	}
	if n, err := ImportCodex(cfg, days); err != nil {
		errs = append(errs, fmt.Errorf("codex: %w", err))
	} else {
		out[AgentCodex] = n
	}
	return out, errors.Join(errs...)
}

// SyncRecent pulls in sessions active within the window, across all agents.
// Incremental and cheap (stat + new bytes only), so it runs before reads:
// a session in another terminal is visible up to its latest written turn.
func SyncRecent(cfg *config.Config, within time.Duration) error {
	cutoff := time.Now().Add(-within)
	var errs []error

	files, _ := filepath.Glob(filepath.Join(cfg.Sources.ClaudeProjects(), "*", "*.jsonl"))
	for _, f := range files {
		if st, err := os.Stat(f); err == nil && st.ModTime().After(cutoff) {
			if err := SyncClaude(cfg, f, "", "", ""); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if st, err := os.Stat(cfg.Sources.OpenCodeDB()); err == nil {
		wal, werr := os.Stat(cfg.Sources.OpenCodeDB() + "-wal")
		if st.ModTime().After(cutoff) || (werr == nil && wal.ModTime().After(cutoff)) {
			days := int(within.Hours()/24) + 1
			if _, err := ImportOpenCode(cfg, days, ""); err != nil {
				errs = append(errs, err)
			}
		}
	}
	_ = filepath.WalkDir(cfg.Sources.CodexSessions(), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "rollout-") {
			return nil
		}
		if info, err := d.Info(); err == nil && info.ModTime().After(cutoff) {
			if err := SyncCodex(cfg, path); err != nil {
				errs = append(errs, err)
			}
		}
		return nil
	})
	return errors.Join(errs...)
}

// Throttle reports whether `name` ran less than `every` ago (and if not, marks it as run now).
func Throttle(cfg *config.Config, name string, every time.Duration) bool {
	path := filepath.Join(cfg.Home, "state", "."+name)
	if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) < every {
		return true
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.WriteFile(path, nil, 0o600)
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return false
}
