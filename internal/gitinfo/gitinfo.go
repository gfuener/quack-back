// Package gitinfo does best-effort repo / branch detection.
package gitinfo

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	remoteRe = regexp.MustCompile(`[:/]([^/:]+/[^/]+?)(?:\.git)?/?$`)
	mu       sync.Mutex
	cache    = map[string][2]string{}
)

// Commit is the latest commit in a repo.
type Commit struct {
	Hash    string
	Subject string
	Body    string
	Time    time.Time
	Files   []string
}

// HeadCommit returns HEAD's hash, message, time and changed files.
func HeadCommit(cwd string) (*Commit, error) {
	out := git(cwd, "log", "-1", "--format=%H%x00%ct%x00%s%x00%b")
	parts := strings.SplitN(out, "\x00", 4)
	if len(parts) < 3 || len(parts[0]) < 12 {
		return nil, fmt.Errorf("no commit")
	}
	ts, _ := strconv.ParseInt(parts[1], 10, 64)
	c := &Commit{Hash: parts[0], Time: time.Unix(ts, 0), Subject: parts[2]}
	if len(parts) == 4 {
		c.Body = parts[3]
	}
	for _, f := range strings.Split(git(cwd, "show", "--name-only", "--format=", "HEAD"), "\n") {
		if f = strings.TrimSpace(f); f != "" {
			c.Files = append(c.Files, f)
		}
	}
	return c, nil
}

func git(cwd string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", cwd}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// NormalizeRemote turns git@github.com:o/r.git or https://github.com/o/r into "o/r".
func NormalizeRemote(url string) string {
	if m := remoteRe.FindStringSubmatch(strings.TrimSpace(url)); m != nil {
		return m[1]
	}
	return ""
}

// Detect returns (repo, branch) for a directory. repo is "owner/name" from the
// origin remote, else the repository's top-level directory name.
func Detect(cwd string) (repo, branch string) {
	if cwd == "" {
		return "", ""
	}
	mu.Lock()
	if v, ok := cache[cwd]; ok {
		mu.Unlock()
		return v[0], v[1]
	}
	mu.Unlock()
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return "", ""
	}
	top := git(cwd, "rev-parse", "--show-toplevel")
	if top != "" {
		branch = git(cwd, "rev-parse", "--abbrev-ref", "HEAD")
		repo = NormalizeRemote(git(cwd, "remote", "get-url", "origin"))
		if repo == "" {
			repo = filepath.Base(top)
		}
	}
	mu.Lock()
	cache[cwd] = [2]string{repo, branch}
	mu.Unlock()
	return repo, branch
}
