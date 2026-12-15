package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v0.3.0", "v0.2.0", true}, {"v0.2.1", "v0.2.0", true}, {"v1.0.0", "v0.9.9", true},
		{"v0.10.0", "v0.9.0", true}, {"v0.2.0", "v0.2.0", false}, {"v0.1.0", "v0.2.0", false},
		{"v0.3.0", "dev", false}, {"garbage", "v0.1.0", false}, {"v0.3.0-rc1", "v0.2.0", true},
	} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// fakeRelease serves a release whose "binary" is a shell script printing reports.
type fakeRelease struct {
	tag, reports string
	badSum       bool
	noPlatform   bool
}

func (f fakeRelease) server(t *testing.T) *httptest.Server {
	name := fmt.Sprintf("quackback_%s_linux_amd64", strings.TrimPrefix(f.tag, "v"))
	script := "#!/bin/sh\necho 'quackback " + f.reports + "'\n"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range []struct{ path, body string }{{name + "/README.md", "hi"}, {name + "/quackback", script}} {
		_ = tw.WriteHeader(&tar.Header{Name: e.path, Mode: 0o755, Size: int64(len(e.body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(e.body))
	}
	tw.Close()
	gz.Close()
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	hexsum := hex.EncodeToString(sum[:])
	if f.badSum {
		hexsum = strings.Repeat("0", 64)
	}
	sums := fmt.Sprintf("%s  %s.tar.gz\n%s  quackback_x_darwin_arm64.tar.gz\n", hexsum, name, strings.Repeat("1", 64))
	if f.noPlatform {
		sums = strings.Repeat("1", 64) + "  other.tar.gz\n"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"tag_name": %q, "draft": false}`, f.tag)
	})
	mux.HandleFunc("/o/r/releases/download/"+f.tag+"/checksums.txt", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(sums)) })
	mux.HandleFunc("/o/r/releases/download/"+f.tag+"/"+name+".tar.gz", func(w http.ResponseWriter, r *http.Request) { w.Write(archive) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func opts(t *testing.T, srv *httptest.Server) (Options, string) {
	exe := filepath.Join(t.TempDir(), "quackback")
	if err := os.WriteFile(exe, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return Options{Repo: "o/r", APIBase: srv.URL, DownloadBase: srv.URL, Current: "v0.2.0",
		Exe: exe, GOOS: "linux", GOARCH: "amd64"}, exe
}

func TestLatestAndInstall(t *testing.T) {
	srv := fakeRelease{tag: "v0.3.0", reports: "v0.3.0"}.server(t)
	o, exe := opts(t, srv)
	tag, err := Latest(context.Background(), o)
	if err != nil || tag != "v0.3.0" {
		t.Fatalf("Latest = %q, %v", tag, err)
	}
	if err := Install(context.Background(), o, tag); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(exe)
	if !strings.Contains(string(b), "quackback v0.3.0") {
		t.Fatalf("binary not replaced: %q", b)
	}
	if st, _ := os.Stat(exe); st.Mode().Perm()&0o100 == 0 {
		t.Fatal("new binary must be executable")
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".quackback-update-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestInstallRefusesBadReleases(t *testing.T) {
	for name, f := range map[string]fakeRelease{
		"checksum mismatch": {tag: "v0.3.0", reports: "v0.3.0", badSum: true},
		"wrong version":     {tag: "v0.3.0", reports: "v0.1.0"},
		"no platform build": {tag: "v0.3.0", reports: "v0.3.0", noPlatform: true},
	} {
		t.Run(name, func(t *testing.T) {
			o, exe := opts(t, f.server(t))
			if err := Install(context.Background(), o, "v0.3.0"); err == nil {
				t.Fatal("expected an error")
			}
			if b, _ := os.ReadFile(exe); string(b) != "old binary" {
				t.Fatal("binary must be untouched after a failed update")
			}
			left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".quackback-update-*"))
			if len(left) != 0 {
				t.Fatalf("temp files left: %v", left)
			}
		})
	}
	if ManagedBy("/opt/homebrew/Cellar/quackback/0.3.0/bin/quackback") != "Homebrew" || ManagedBy("/home/me/.local/bin/quackback") != "" {
		t.Fatal("ManagedBy")
	}
	if err := Install(context.Background(), Options{Exe: "/opt/homebrew/Cellar/quackback/0.3.0/bin/quackback", GOOS: "linux", GOARCH: "amd64"}, "v0.3.0"); err == nil {
		t.Fatal("Homebrew installs must not be replaced")
	}
	if err := Install(context.Background(), Options{Exe: "/x", GOOS: "linux", GOARCH: "amd64"}, "latest"); err == nil {
		t.Fatal("non-version tags must be refused")
	}
}
