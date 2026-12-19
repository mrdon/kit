package agents

import (
	"strings"
	"testing"
	"time"
)

func TestFormatExec_SaysWhenTheSandboxKilledTheCommand(t *testing.T) {
	got := formatExec(SandboxExecResult{ExitCode: 137, Stdout: "partial\n", Killed: "disk budget exceeded"}, time.Minute)
	if !strings.HasPrefix(got, "KILLED: the sandbox stopped the command (disk budget exceeded)") || !strings.Contains(got, "partial") {
		t.Errorf("got %q", got)
	}
	if strings.Contains(got, "exit code") {
		t.Errorf("a killed command's exit code is noise: %q", got)
	}
}

func TestClipLines(t *testing.T) {
	text := "one\ntwo\nthree\nfour\n"
	if got := clipLines(text, 2, 2); got != "two\nthree\n[showing lines 2-3 of 4; read on with offset 4]" {
		t.Errorf("window = %q", got)
	}
	if got := clipLines(text, 1, 0); got != text {
		t.Errorf("whole file = %q", got)
	}
	if got := clipLines(text, 9, 1); !strings.Contains(got, "past the end") {
		t.Errorf("past the end = %q", got)
	}
	long := strings.Repeat("x", readMaxBytes+500)
	if got := clipLines(long, 1, 0); len(got) > readMaxBytes+200 || !strings.Contains(got, "is cut") {
		t.Errorf("one huge line should be cut, got %d bytes", len(got))
	}
	many := strings.Repeat("line\n", readMaxLines+10)
	if got := clipLines(many, 1, 0); !strings.Contains(got, "read on with offset 2001") {
		t.Errorf("a long file should say how to read on: %.60q", got[len(got)-60:])
	}
}

func TestGlobRegexp(t *testing.T) {
	for _, tc := range []struct {
		pattern, path string
		want          bool
	}{
		{"keep/**/*.csv", "keep/agent/x.csv", true},
		{"keep/**/*.csv", "keep/x.csv", true},
		{"keep/*.csv", "keep/agent/x.csv", false},
		{"**/*.py", "tmp/a/b/c.py", true},
		{"*.py", "c.py", true},
		{"*.py", "tmp/c.py", false},
		{"tmp/?.txt", "tmp/a.txt", true},
		{"tmp/?.txt", "tmp/ab.txt", false},
		{"a.b", "axb", false},
		{"keep/**", "keep/agent/users/x/y", true},
		{"caf\u00e9/*.md", "caf\u00e9/menu.md", true},
	} {
		re, err := globRegexp(tc.pattern)
		if err != nil {
			t.Fatalf("%s: %v", tc.pattern, err)
		}
		if got := re.MatchString(tc.path); got != tc.want {
			t.Errorf("%s vs %s = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestCleanWorkspacePath(t *testing.T) {
	for in, want := range map[string]string{
		"keep/agent/x.csv":            "keep/agent/x.csv",
		"/workspace/keep/agent/x.csv": "keep/agent/x.csv",
		"./tmp/../keep/a":             "keep/a",
		"/workspace":                  ".",
	} {
		if got, err := cleanWorkspacePath(in); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "/etc/passwd", "../x", "keep/../../x", "/workspace/../etc"} {
		if got, err := cleanWorkspacePath(in); err == nil {
			t.Errorf("%q was accepted as %q", in, got)
		}
	}
}

func TestLayoutResolve(t *testing.T) {
	if got := safeDir("Front of House / Bar", "fallback"); got != "Front-of-House---Bar" {
		t.Errorf("safeDir = %q", got)
	}
	if got := safeDir("../..", "fallback"); got != "fallback" {
		t.Errorf("safeDir of dots = %q, want the fallback", got)
	}
}
