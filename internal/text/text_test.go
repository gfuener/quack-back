package text

import (
	"strings"
	"testing"
)

func TestPickErrorLine(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"python traceback", "Traceback (most recent call last):\n  File \"/x/a.py\", line 3, in <module>\n    import foo\nModuleNotFoundError: No module named 'foo'",
			"ModuleNotFoundError: No module named 'foo'"},
		{"make wrapper demoted", "cc -o app main.o -lssl\nld: library not found for -lssl\nmake: *** [build] Error 2",
			"ld: library not found for -lssl"},
		{"node", "> jest\nError: Cannot find module 'express'\nRequire stack:\n- /a/b/app.js",
			"Error: Cannot find module 'express'"},
		{"rust", "   Compiling app v0.1.0\nerror[E0425]: cannot find value `x` in this scope\n --> src/main.rs:2:5",
			"error[E0425]: cannot find value `x` in this scope"},
		{"shell", "zsh: command not found: pnpm", "zsh: command not found: pnpm"},
		{"plain", "something odd happened", "something odd happened"},
	}
	for _, c := range cases {
		if got := PickErrorLine(c.in); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestSignatureStableAcrossPathsAndNumbers(t *testing.T) {
	_, a := ErrorSignature("Error: ENOENT: no such file or directory, open '/Users/alice/proj/config/app.json' at line 12")
	_, b := ErrorSignature("Error: ENOENT: no such file or directory, open '/home/bob/work/config/app.json' at line 99")
	if a == "" || a != b {
		t.Fatalf("signatures differ: %q vs %q", a, b)
	}
	_, c := ErrorSignature("Error: EACCES: permission denied")
	if c == a {
		t.Fatal("different errors share a signature")
	}
	if _, s := ErrorSignature("   \n "); s != "" {
		t.Fatalf("empty input should have no signature, got %q", s)
	}
}

func TestRedact(t *testing.T) {
	r, err := NewRedactor([]string{`acme-internal-\w+`})
	if err != nil {
		t.Fatal(err)
	}
	in := strings.Join([]string{
		"token ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"export OPENAI_API_KEY=sk-proj-abcdefghijklmnopqrstuvwxyz",
		"DATABASE_PASSWORD: 'hunter2'",
		"postgres://admin:s3cret@db.example.com/app",
		"Authorization: Bearer abcdefghijklmnopqrstuvwxyz123456",
		"aws AKIAABCDEFGHIJKLMNOP",
		"host acme-internal-db01",
	}, "\n")
	out := r.Redact(in)
	for _, secret := range []string{"ghp_abc", "sk-proj", "hunter2", "s3cret", "abcdefghijklmnopqrstuvwxyz123456", "AKIAABCDEFGHIJKLMNOP", "acme-internal-db01"} {
		if strings.Contains(out, secret) {
			t.Errorf("secret %q survived redaction:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "db.example.com/app") {
		t.Errorf("redaction removed too much: %s", out)
	}
}

func TestTerms(t *testing.T) {
	got := Terms("Please help: the pytest run fails with ModuleNotFoundError in src/app.py!", 10)
	want := []string{"pytest", "run", "fails", "modulenotfounderror", "src/app.py"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestTrimKeepsHeadAndTail(t *testing.T) {
	s := strings.Repeat("a", 100) + "THE END"
	out := Trim(s, 60)
	if !strings.HasPrefix(out, "aaaa") || !strings.HasSuffix(out, "THE END") || len([]rune(out)) > 70 {
		t.Fatalf("bad trim: %q", out)
	}
}
