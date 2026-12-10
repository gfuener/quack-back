package query

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// RecurringError is an error signature seen more than once.
type RecurringError struct {
	ErrorSig    string    `json:"error_sig"`
	Summary     string    `json:"summary"`
	Count       int64     `json:"count"`
	Sessions    int64     `json:"sessions"`
	Repos       []string  `json:"repos"`
	LastSeen    time.Time `json:"last_seen"`
	HasFix      bool      `json:"has_fix"`
	LastCommand string    `json:"last_command,omitempty"`
}

// HotFile is a file that keeps showing up in sessions and fixes.
type HotFile struct {
	File     string `json:"file"`
	Mentions int64  `json:"mentions"`
	Trouble  int64  `json:"trouble"` // mentions in error / dead_end events
}

// FailingCommand groups failures by the first word or two of the command.
type FailingCommand struct {
	Command  string    `json:"command"`
	Failures int64     `json:"failures"`
	Distinct int64     `json:"distinct_errors"`
	LastSeen time.Time `json:"last_seen"`
}

// Theme is a tag that keeps coming up, i.e. what you've been working on.
type Theme struct {
	Tag      string    `json:"tag"`
	Count    int64     `json:"count"`
	Kinds    []string  `json:"kinds"`
	LastSeen time.Time `json:"last_seen"`
}

// RepoActivity summarizes work per repo.
type RepoActivity struct {
	Repo       string    `json:"repo"`
	Sessions   int64     `json:"sessions"`
	Tasks      int64     `json:"tasks"`
	Knowledge  int64     `json:"knowledge"` // patterns + decisions + fixes + dead ends
	LastActive time.Time `json:"last_active"`
}

// AgentStats summarizes activity per agent.
type AgentStats struct {
	Agent    string `json:"agent"`
	Sessions int64  `json:"sessions"`
	Errors   int64  `json:"errors"`
	Fixes    int64  `json:"fixes"`
	DeadEnds int64  `json:"dead_ends"`
}

// Insights is the result of an insights scan.
type Insights struct {
	Days            int              `json:"days"`
	Repo            string           `json:"repo,omitempty"`
	Repos           []RepoActivity   `json:"repos"`
	Themes          []Theme          `json:"themes"`
	RecurringErrors []RecurringError `json:"recurring_errors"`
	HotFiles        []HotFile        `json:"hot_files"`
	FailingCommands []FailingCommand `json:"failing_commands"`
	Agents          []AgentStats     `json:"agents"`
}

// Insights scans the last `days` days (optionally one repo) for recurring trouble.
func (db *DB) Insights(repo string, days, limit int) (*Insights, error) {
	if days <= 0 {
		days = 30
	}
	if limit <= 0 {
		limit = 8
	}
	since := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour).Format("2006-01-02 15:04:05")
	scope := "t >= ?::TIMESTAMP"
	args := []any{since}
	if repo != "" {
		scope += " AND repo = ?"
		args = append(args, repo)
	}
	p := &Insights{Days: days, Repo: repo}

	// Where the work happened.
	rows, err := db.Query(fmt.Sprintf(`
SELECT coalesce(repo, '(no repo)'),
       count(DISTINCT session_id) FILTER (WHERE session_id IS NOT NULL),
       count(*) FILTER (WHERE kind = 'task'),
       count(*) FILTER (WHERE kind IN ('pattern', 'decision', 'fix', 'dead_end')),
       max(t)
FROM events WHERE %s GROUP BY 1 ORDER BY 5 DESC LIMIT ?`, scope), append(args, limit)...)
	if err != nil {
		return nil, err
	}
	err = each(rows, func() error {
		var r RepoActivity
		if err := rows.Scan(&r.Repo, &r.Sessions, &r.Tasks, &r.Knowledge, &r.LastActive); err != nil {
			return err
		}
		p.Repos = append(p.Repos, r)
		return nil
	})
	if err != nil {
		return nil, err
	}

	// What it was about: tags, minus the ones quackback adds automatically.
	rows, err = db.Query(fmt.Sprintf(`
SELECT tag, count(*), to_json(list(DISTINCT kind ORDER BY kind))::VARCHAR, max(t) FROM (
  SELECT lower(unnest(tags)) AS tag, kind, t FROM events WHERE kind <> 'error' AND %s)
WHERE tag NOT IN ('bash', 'commit') AND tag NOT LIKE 'exit:%%'
GROUP BY tag ORDER BY 2 DESC, 4 DESC LIMIT ?`, scope), append(args, limit)...)
	if err != nil {
		return nil, err
	}
	err = each(rows, func() error {
		var th Theme
		var kinds string
		if err := rows.Scan(&th.Tag, &th.Count, &kinds, &th.LastSeen); err != nil {
			return err
		}
		_ = json.Unmarshal([]byte(kinds), &th.Kinds)
		p.Themes = append(p.Themes, th)
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Recurring errors, and whether a fix / dead end was ever recorded for the same signature.
	rows, err = db.Query(fmt.Sprintf(`
WITH e AS (SELECT * FROM events WHERE kind = 'error' AND error_sig IS NOT NULL AND %s),
     f AS (SELECT DISTINCT error_sig FROM events WHERE kind IN ('fix', 'dead_end') AND error_sig IS NOT NULL)
SELECT e.error_sig, arg_max(e.summary, e.t), sum(e.occurrences), count(DISTINCT e.session_id),
       coalesce(to_json(list(DISTINCT e.repo) FILTER (WHERE e.repo IS NOT NULL))::VARCHAR, '[]'), max(e.t),
       bool_or(f.error_sig IS NOT NULL), coalesce(arg_max(e.command, e.t), '')
FROM e LEFT JOIN f ON f.error_sig = e.error_sig
GROUP BY e.error_sig HAVING sum(e.occurrences) >= 2
ORDER BY sum(e.occurrences) DESC, max(e.t) DESC LIMIT ?`, scope), append(args, limit)...)
	if err != nil {
		return nil, err
	}
	err = each(rows, func() error {
		var r RecurringError
		var repos string
		if err := rows.Scan(&r.ErrorSig, &r.Summary, &r.Count, &r.Sessions, &repos, &r.LastSeen, &r.HasFix, &r.LastCommand); err != nil {
			return err
		}
		_ = json.Unmarshal([]byte(repos), &r.Repos)
		p.RecurringErrors = append(p.RecurringErrors, r)
		return nil
	})
	if err != nil {
		return nil, err
	}

	rows, err = db.Query(fmt.Sprintf(`
SELECT f, count(*), count(*) FILTER (WHERE kind IN ('error', 'dead_end'))
FROM (SELECT unnest(files) AS f, kind FROM events WHERE %s)
GROUP BY f ORDER BY 2 DESC, 3 DESC LIMIT ?`, scope), append(args, limit)...)
	if err != nil {
		return nil, err
	}
	err = each(rows, func() error {
		var h HotFile
		if err := rows.Scan(&h.File, &h.Mentions, &h.Trouble); err != nil {
			return err
		}
		p.HotFiles = append(p.HotFiles, h)
		return nil
	})
	if err != nil {
		return nil, err
	}

	rows, err = db.Query(fmt.Sprintf(`
SELECT cmd, sum(occurrences), count(DISTINCT error_sig), max(t) FROM (
  SELECT regexp_extract(trim(command), '^(\S+(\s+[^-\s]\S*)?)', 1) AS cmd, occurrences, error_sig, t
  FROM events WHERE kind = 'error' AND command IS NOT NULL AND command <> '' AND %s)
WHERE cmd <> '' GROUP BY cmd HAVING sum(occurrences) >= 2
ORDER BY 2 DESC LIMIT ?`, scope), append(args, limit)...)
	if err != nil {
		return nil, err
	}
	err = each(rows, func() error {
		var c FailingCommand
		if err := rows.Scan(&c.Command, &c.Failures, &c.Distinct, &c.LastSeen); err != nil {
			return err
		}
		p.FailingCommands = append(p.FailingCommands, c)
		return nil
	})
	if err != nil {
		return nil, err
	}

	rows, err = db.Query(fmt.Sprintf(`
SELECT coalesce(agent, 'unknown'),
       count(*) FILTER (WHERE kind = 'session'),
       coalesce(sum(occurrences) FILTER (WHERE kind = 'error'), 0),
       count(*) FILTER (WHERE kind = 'fix'),
       count(*) FILTER (WHERE kind = 'dead_end')
FROM events WHERE %s GROUP BY 1 ORDER BY 2 DESC, 1`, scope), args...)
	if err != nil {
		return nil, err
	}
	err = each(rows, func() error {
		var a AgentStats
		if err := rows.Scan(&a.Agent, &a.Sessions, &a.Errors, &a.Fixes, &a.DeadEnds); err != nil {
			return err
		}
		p.Agents = append(p.Agents, a)
		return nil
	})
	return p, err
}

// Stats describes what is stored.
type Stats struct {
	Home         string           `json:"home"`
	RawFiles     int              `json:"raw_files"`
	ArchiveFiles int              `json:"archive_files"`
	Bytes        int64            `json:"bytes"`
	Events       int64            `json:"events"`
	ByKind       map[string]int64 `json:"by_kind"`
	Oldest       *time.Time       `json:"oldest,omitempty"`
	Newest       *time.Time       `json:"newest,omitempty"`
}

// Stats counts stored events and files.
func (db *DB) Stats() (*Stats, error) {
	s := &Stats{Home: db.cfg.Home, ByKind: map[string]int64{}}
	raw, arch := RawFiles(db.cfg), ArchiveFiles(db.cfg)
	s.RawFiles, s.ArchiveFiles = len(raw), len(arch)
	s.Bytes = sizeOf(raw) + sizeOf(arch)
	rows, err := db.Query("SELECT kind, count(*) FROM events GROUP BY kind ORDER BY 2 DESC")
	if err != nil {
		return nil, err
	}
	err = each(rows, func() error {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return err
		}
		s.ByKind[k] = n
		s.Events += n
		return nil
	})
	if err != nil {
		return nil, err
	}
	var oldest, newest sql.NullTime
	if err := db.QueryRow("SELECT min(t), max(t) FROM events").Scan(&oldest, &newest); err != nil {
		return nil, err
	}
	if oldest.Valid {
		s.Oldest, s.Newest = &oldest.Time, &newest.Time
	}
	return s, nil
}

func each(rows *sql.Rows, fn func() error) error {
	defer rows.Close()
	for rows.Next() {
		if err := fn(); err != nil {
			return err
		}
	}
	return rows.Err()
}

func sizeOf(files []string) int64 {
	var n int64
	for _, f := range files {
		if st, err := os.Stat(f); err == nil {
			n += st.Size()
		}
	}
	return n
}
