// Package update replaces the running quackback binary with a published release.
//
// It is the only code in quackback that uses the network, and it runs only when
// the person runs `quackback update`: there are no background checks.
//
// Steps: ask GitHub for the latest release, download this platform's archive and
// checksums.txt, verify the SHA-256, extract the binary next to the current one,
// check that it runs and reports the expected version, then rename it into place.
package update

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Options configure an update. Zero values mean the real GitHub repo and this binary.
type Options struct {
	Repo         string // owner/name
	APIBase      string // https://api.github.com
	DownloadBase string // https://github.com
	Client       *http.Client
	Current      string // running version, e.g. v0.2.0
	Exe          string // path of the binary to replace
	GOOS, GOARCH string
}

func (o *Options) defaults() error {
	if o.Repo == "" {
		o.Repo = "gfuener/quack-back"
	}
	if o.APIBase == "" {
		o.APIBase = "https://api.github.com"
	}
	if o.DownloadBase == "" {
		o.DownloadBase = "https://github.com"
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 2 * time.Minute}
	}
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	if o.GOARCH == "" {
		o.GOARCH = runtime.GOARCH
	}
	if o.Exe == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if exe, err = filepath.EvalSymlinks(exe); err != nil {
			return err
		}
		o.Exe = exe
	}
	return nil
}

var errNotFound = errors.New("not found")

// ErrDevBuild means the running binary wasn't built from a release tag.
var ErrDevBuild = errors.New("this quackback was built from source (version dev), so update won't replace it; " +
	"rebuild from source, or install a release with install.sh")

// ManagedBy names the package manager that owns exe ("" if none): those
// installs must be upgraded with that package manager, not replaced in place.
func ManagedBy(exe string) string {
	if strings.Contains(filepath.ToSlash(exe), "/Cellar/") {
		return "Homebrew"
	}
	return ""
}

// Latest returns the tag of the latest published release.
func Latest(ctx context.Context, o Options) (string, error) {
	if err := o.defaults(); err != nil {
		return "", err
	}
	body, err := get(ctx, o, fmt.Sprintf("%s/repos/%s/releases/latest", o.APIBase, o.Repo), 1<<20)
	if err != nil {
		return "", fmt.Errorf("checking the latest release: %w", err)
	}
	var rel struct {
		Tag string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &rel); err != nil || rel.Tag == "" {
		return "", fmt.Errorf("checking the latest release: unexpected response from GitHub")
	}
	return rel.Tag, nil
}

// Newer reports whether release tag a is newer than b (vMAJOR.MINOR.PATCH).
// Unparseable versions are never newer.
func Newer(a, b string) bool {
	pa, oka := parse(a)
	pb, okb := parse(b)
	if !oka || !okb {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func parse(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// Install downloads release tag, verifies it and replaces o.Exe with it.
func Install(ctx context.Context, o Options, tag string) error {
	if err := o.defaults(); err != nil {
		return err
	}
	if _, ok := parse(tag); !ok {
		return fmt.Errorf("%q is not a release version (want vX.Y.Z)", tag)
	}
	if m := ManagedBy(o.Exe); m != "" {
		return fmt.Errorf("%s was installed with %s; upgrade it with %s instead", o.Exe, m, m)
	}
	if o.GOOS != "darwin" && o.GOOS != "linux" {
		return fmt.Errorf("no release builds for %s yet", o.GOOS)
	}
	name := fmt.Sprintf("quackback_%s_%s_%s", strings.TrimPrefix(tag, "v"), o.GOOS, o.GOARCH)
	base := fmt.Sprintf("%s/%s/releases/download/%s/", o.DownloadBase, o.Repo, tag)

	// Fail early if we can't write next to the binary.
	dir := filepath.Dir(o.Exe)
	tmp, err := os.CreateTemp(dir, ".quackback-update-*")
	if err != nil {
		return fmt.Errorf("can't write to %s (%w); rerun with the permissions you installed it with, e.g. sudo", dir, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) // no-op once renamed

	sums, err := get(ctx, o, base+"checksums.txt", 1<<20)
	if errors.Is(err, errNotFound) {
		tmp.Close()
		return fmt.Errorf("there is no published release %s", tag)
	}
	if err != nil {
		tmp.Close()
		return fmt.Errorf("downloading checksums: %w", err)
	}
	want, err := checksumFor(sums, name+".tar.gz")
	if err != nil {
		tmp.Close()
		return err
	}
	archive, err := get(ctx, o, base+name+".tar.gz", 256<<20)
	if err != nil {
		tmp.Close()
		return fmt.Errorf("downloading %s.tar.gz: %w", name, err)
	}
	sum := sha256.Sum256(archive)
	if got := hex.EncodeToString(sum[:]); got != want {
		tmp.Close()
		return fmt.Errorf("checksum mismatch for %s.tar.gz: refusing to install it", name)
	}
	bin, err := extract(archive, name+"/quackback")
	if err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(bin); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return err
	}

	// The new binary must run here and be the version we asked for.
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, tmpPath, "version").Output()
	if err != nil {
		return fmt.Errorf("the downloaded binary doesn't run on this machine: %w", err)
	}
	if got := strings.TrimSpace(string(out)); !strings.HasSuffix(got, " "+tag) {
		return fmt.Errorf("the downloaded binary reports %q, expected %s", got, tag)
	}
	if err := os.Rename(tmpPath, o.Exe); err != nil {
		return fmt.Errorf("replacing %s: %w", o.Exe, err)
	}
	return nil
}

func get(ctx context.Context, o Options, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "quackback-updater")
	resp, err := o.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s: response too large", url)
	}
	return body, nil
}

// checksumFor finds a file's SHA-256 in sha256sum / shasum output.
func checksumFor(sums []byte, file string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(strings.TrimPrefix(f[1], "*"), "./") == file {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("no checksum for %s in the release (is there a build for this platform?)", file)
}

func extract(archive []byte, path string) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s not found in the release archive", path)
		}
		if err != nil {
			return nil, err
		}
		if h.Name == path && h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, 256<<20))
		}
	}
}
