// Package text has the string helpers: secret redaction, error signatures,
// search-term extraction and trimming.
package text

import (
	"crypto/sha1"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode/utf8"
)

// --- redaction ---------------------------------------------------------------

type rule struct {
	re   *regexp.Regexp
	repl string
}

var secretRules = []rule{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`), "<redacted:private-key>"},
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), "<redacted>"},
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`), "<redacted>"},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`), "<redacted>"},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{20,}`), "<redacted>"},
	{regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`), "<redacted>"},
	{regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{35}\b`), "<redacted>"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), "<redacted:jwt>"},
	{regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._\-~+/]{16,}=*`), "Bearer <redacted>"},
	{regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`), "${1}<redacted>@"},
	{regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:SECRET|TOKEN|PASSWORD|PASSWD|API_?KEY|PRIVATE_KEY|ACCESS_KEY)[A-Z0-9_]*)(\s*[=:]\s*)['"]?[^\s'"]+['"]?`), "${1}${2}<redacted>"},
}

// Redactor applies the built-in secret patterns plus user-supplied ones.
type Redactor struct{ extra []*regexp.Regexp }

// NewRedactor compiles extra patterns; invalid ones are returned as an error.
func NewRedactor(extra []string) (*Redactor, error) {
	r := &Redactor{}
	for _, p := range extra {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, err
		}
		r.extra = append(r.extra, re)
	}
	return r, nil
}

func (r *Redactor) Redact(s string) string {
	if s == "" {
		return s
	}
	for _, rl := range secretRules {
		s = rl.re.ReplaceAllString(s, rl.repl)
	}
	if r != nil {
		for _, re := range r.extra {
			s = re.ReplaceAllString(s, "<redacted>")
		}
	}
	return s
}

// --- error signatures -----------------------------------------------------------

var (
	strongRe = regexp.MustCompile(`(?i)(\b\w*(error|exception)\b\s*[:\[(]|^\s*error\b|^\s*fatal\b|\bpanic:|^E\s{2,}\S|npm ERR!|\bcommand not found\b|\bno such file or directory\b|\bpermission denied\b|\bsegmentation fault\b)`)
	typedRe  = regexp.MustCompile(`\w+(Error|Exception)\b`)
	weakRe   = regexp.MustCompile(`(?i)\b(error|failed|failure|cannot|can't|unable|not found|denied|refused|undefined|invalid|missing|timeout|timed out)\b`)
	noiseRe  = regexp.MustCompile(`(?i)^\s*(traceback \(most recent call last\)|at \S+ \(|file ".*", line \d+)`)
	// Generic "something failed" wrappers: only used when nothing more specific exists.
	wrapperRe = regexp.MustCompile(`(?i)(make(\[\d+\])?: \*\*\*|command failed with exit code|exited with (code|status)|exit status \d+|npm ERR! (code|errno|syscall|path|command|A complete log)|^error:? (script|process|command) .*(failed|exited)|^\s*(error|failed|failure)[.!:]?\s*$|^FAILED\b|^ELIFECYCLE|returned non-zero exit status)`)

	ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	uuidRe = regexp.MustCompile(`\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	tsRe   = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[t ]\d{2}:\d{2}:\d{2}(\.\d+)?z?`)
	pathRe = regexp.MustCompile(`(?:[a-z]:)?(?:[\\/][\w.@+-]+){2,}[\\/]?`)
	hexRe  = regexp.MustCompile(`0x[0-9a-f]+`)
	hashRe = regexp.MustCompile(`\b[0-9a-f]{12,}\b`)
	numRe  = regexp.MustCompile(`\d+`)
	wsRe   = regexp.MustCompile(`\s+`)
)

// PickErrorLine chooses the line of tool output most likely to be "the error".
func PickErrorLine(s string) string {
	var lines []string
	for _, ln := range strings.Split(ansiRe.ReplaceAllString(s, ""), "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			lines = append(lines, ln)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	var strong, typed, weak, wrappers []string
	for _, ln := range lines {
		if noiseRe.MatchString(ln) {
			continue
		}
		if wrapperRe.MatchString(ln) {
			wrappers = append(wrappers, ln)
			continue
		}
		if strongRe.MatchString(ln) {
			strong = append(strong, ln)
			if typedRe.MatchString(ln) {
				typed = append(typed, ln)
			}
		} else if weakRe.MatchString(ln) {
			weak = append(weak, ln)
		}
	}
	switch {
	case len(typed) > 0: // tracebacks put the concrete exception last
		return typed[len(typed)-1]
	case len(strong) > 0: // most CLIs print the error first
		return strong[0]
	case len(weak) > 0:
		return weak[0]
	case len(wrappers) > 0:
		return wrappers[0]
	}
	return lines[0]
}

// NormalizeError reduces an error message to a stable, comparable form:
// paths, numbers, hashes, uuids and timestamps are replaced with placeholders.
func NormalizeError(s string) string {
	n := strings.ToLower(PickErrorLine(s))
	n = uuidRe.ReplaceAllString(n, "<uuid>")
	n = tsRe.ReplaceAllString(n, "<ts>")
	n = pathRe.ReplaceAllString(n, "<path>")
	n = hexRe.ReplaceAllString(n, "<hex>")
	n = hashRe.ReplaceAllString(n, "<hash>")
	n = numRe.ReplaceAllString(n, "<n>")
	n = strings.TrimSpace(wsRe.ReplaceAllString(n, " "))
	return truncRunes(n, 240)
}

// Signature is a short stable hash of a normalized error ("" for empty input).
func Signature(normalized string) string {
	if normalized == "" {
		return ""
	}
	h := sha1.Sum([]byte(normalized))
	return hex.EncodeToString(h[:])[:12]
}

// ErrorSignature returns (normalized message, signature).
func ErrorSignature(s string) (string, string) {
	n := NormalizeError(s)
	return n, Signature(n)
}

// --- search terms ---------------------------------------------------------------

var (
	termRe = regexp.MustCompile(`[a-z0-9][a-z0-9_.\-/]{2,}`)
	stop   = map[string]bool{}
)

func init() {
	for _, w := range strings.Fields(`the and for with that this from have has had was were are you
	your our not but can could would should will just like into onto then than them they their
	there what when where which while how why who whom does did doing done been being its it's
	about also some any all please help need want make fix issue problem getting get got use
	using used see seems let lets now here look looking try trying`) {
		stop[w] = true
	}
}

// Terms extracts distinct, lowercase search terms from free text.
func Terms(q string, max int) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range termRe.FindAllString(strings.ToLower(q), -1) {
		t = strings.Trim(t, ".-/")
		if len(t) < 3 || stop[t] || seen[t] || isDigits(t) {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if len(out) >= max {
			break
		}
	}
	return out
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// --- trimming -------------------------------------------------------------------

// Trim shortens long text keeping the head and the tail (errors usually live at the end).
func Trim(s string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	head := limit / 3
	tail := limit - head - 15
	if tail < 0 {
		tail = 0
	}
	return string(r[:head]) + "\n…[trimmed]…\n" + string(r[len(r)-tail:])
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// FirstLine returns the first non-empty line, truncated.
func FirstLine(s string, n int) string {
	for _, ln := range strings.Split(s, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			return truncRunes(ln, n)
		}
	}
	return ""
}
