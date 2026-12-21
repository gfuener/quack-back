// Package format renders query results as compact text for agents and humans.
package format

import (
	"fmt"
	"strings"
	"time"

	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/text"
)

var outcomeMark = map[string]string{"worked": " ✓worked", "partial": " ~partial", "reverted": " ✗reverted"}

// Age renders a timestamp as "3h ago" / "5d ago".
func Age(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", max(int(d.Minutes()), 0))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// Hits renders recall / recent results. detailChars bounds the details shown per hit.
func Hits(hits []query.Hit, detailChars int) string {
	if len(hits) == 0 {
		return "No matching memories."
	}
	now := time.Now().UTC()
	var b strings.Builder
	for i, h := range hits {
		if i > 0 {
			b.WriteString("\n")
		}
		where := h.Repo
		if where == "" {
			where = "(no repo)"
		}
		if h.Branch != "" && h.Branch != "HEAD" {
			where += "@" + h.Branch
		}
		fmt.Fprintf(&b, "[%s%s] %s · %s · %s · id=%s", h.Kind, outcomeMark[h.Outcome], Age(h.T, now), where, h.Agent, h.ID)
		if h.Occurrences > 1 {
			fmt.Fprintf(&b, " · seen %d×", h.Occurrences)
		}
		if h.Score != 0 {
			fmt.Fprintf(&b, " · score %.2f", h.Score)
		}
		if h.Similarity != 0 {
			fmt.Fprintf(&b, " · similarity %.2f", h.Similarity)
		}
		fmt.Fprintf(&b, "\n  %s\n", oneLine(h.Summary))
		if h.Command != "" {
			fmt.Fprintf(&b, "  $ %s\n", oneLine(text.Trim(h.Command, 200)))
		}
		if d := strings.TrimSpace(h.Details); d != "" && detailChars > 0 && d != strings.TrimSpace(h.Summary) {
			fmt.Fprintf(&b, "  %s\n", indent(text.Trim(d, detailChars)))
		}
		if len(h.Files) > 0 {
			files := h.Files
			more := ""
			if len(files) > 8 {
				more = fmt.Sprintf(" (+%d more)", len(files)-8)
				files = files[:8]
			}
			fmt.Fprintf(&b, "  files: %s%s\n", strings.Join(files, ", "), more)
		}
		if len(h.Tags) > 0 {
			fmt.Fprintf(&b, "  tags: %s\n", strings.Join(h.Tags, ", "))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// Insights renders an insights scan.
func Insights(p *query.Insights) string {
	now := time.Now().UTC()
	var b strings.Builder
	scope := "all repos"
	if p.Repo != "" {
		scope = p.Repo
	}
	fmt.Fprintf(&b, "Insights over the last %d days (%s)\n", p.Days, scope)

	b.WriteString("\nWhere you worked:\n")
	if len(p.Repos) == 0 {
		b.WriteString("  nothing recorded\n")
	}
	for _, r := range p.Repos {
		fmt.Fprintf(&b, "  %-32s %d sessions, %d tasks, %d patterns/decisions/fixes · last %s\n",
			r.Repo, r.Sessions, r.Tasks, r.Knowledge, Age(r.LastActive, now))
	}

	b.WriteString("\nThemes (tags):\n")
	if len(p.Themes) == 0 {
		b.WriteString("  none yet (add tags when recording)\n")
	}
	for _, t := range p.Themes {
		fmt.Fprintf(&b, "  %-24s %d× (%s) · last %s\n", t.Tag, t.Count, strings.Join(t.Kinds, ", "), Age(t.LastSeen, now))
	}

	b.WriteString("\nRecurring errors:\n")
	if len(p.RecurringErrors) == 0 {
		b.WriteString("  none\n")
	}
	for _, r := range p.RecurringErrors {
		fix := "no fix recorded"
		if r.HasFix {
			fix = "fix/dead-end recorded"
		}
		fmt.Fprintf(&b, "  %d× in %d sessions · last %s · %s · sig=%s\n    %s\n",
			r.Count, r.Sessions, Age(r.LastSeen, now), fix, r.ErrorSig, oneLine(r.Summary))
		if r.LastCommand != "" {
			fmt.Fprintf(&b, "    $ %s\n", oneLine(text.Trim(r.LastCommand, 160)))
		}
	}

	b.WriteString("\nFailing commands:\n")
	if len(p.FailingCommands) == 0 {
		b.WriteString("  none\n")
	}
	for _, c := range p.FailingCommands {
		fmt.Fprintf(&b, "  %-28s %d failures, %d distinct errors, last %s\n", c.Command, c.Failures, c.Distinct, Age(c.LastSeen, now))
	}

	b.WriteString("\nHot files:\n")
	if len(p.HotFiles) == 0 {
		b.WriteString("  none\n")
	}
	for _, f := range p.HotFiles {
		fmt.Fprintf(&b, "  %-50s %d mentions (%d in errors/dead ends)\n", f.File, f.Mentions, f.Trouble)
	}

	b.WriteString("\nAgents:\n")
	if len(p.Agents) == 0 {
		b.WriteString("  none\n")
	}
	for _, a := range p.Agents {
		fmt.Fprintf(&b, "  %-14s %d sessions, %d errors, %d fixes, %d dead ends\n", a.Agent, a.Sessions, a.Errors, a.Fixes, a.DeadEnds)
	}
	return strings.TrimRight(b.String(), "\n")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func indent(s string) string { return strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n  ") }

// Sessions renders a session list.
func Sessions(list []query.SessionInfo) string {
	if len(list) == 0 {
		return "No sessions found."
	}
	now := time.Now().UTC()
	var b strings.Builder
	for _, s := range list {
		state := "last active " + Age(s.LastActive, now)
		if s.Active {
			state = "ACTIVE (" + Age(s.LastActive, now) + ")"
		}
		if s.LikelySelf {
			state += " · likely this session"
		}
		title := s.Title
		if title == "" {
			title = s.LastPrompt
		}
		fmt.Fprintf(&b, "%s · %s · %s · %d turns · %s\n  %s\n", s.SessionID, s.Agent, orNone(s.Repo), s.Turns, state, oneLine(title))
		if s.LastPrompt != "" && s.LastPrompt != title {
			fmt.Fprintf(&b, "  last prompt: %s\n", oneLine(s.LastPrompt))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// TurnHits renders transcript search results.
func TurnHits(hits []query.TurnHit) string {
	if len(hits) == 0 {
		return "No matching transcripts."
	}
	now := time.Now().UTC()
	var b strings.Builder
	for i, h := range hits {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "turn-%s · %s · %s · %s · session %s · matched %d/%d terms\n", h.TurnID, Age(h.T, now), orNone(h.Repo), h.Agent, h.SessionID, h.Hits, h.Terms)
		if h.Prompt != "" {
			fmt.Fprintf(&b, "  prompt: %s\n", oneLine(text.Trim(h.Prompt, 300)))
		}
		if h.Snippet != "" {
			fmt.Fprintf(&b, "  …%s…\n", h.Snippet)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func orNone(s string) string {
	if s == "" {
		return "(no repo)"
	}
	return s
}
