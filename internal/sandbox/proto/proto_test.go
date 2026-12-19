package proto

import (
	"errors"
	"testing"
)

func TestCleanRelPath(t *testing.T) {
	good := map[string]string{
		"keep/a.txt":       "keep/a.txt",
		"./keep//a.txt":    "keep/a.txt",
		"keep/x/../a.txt":  "keep/a.txt",
		"tmp":              "tmp",
		"keep/..hidden":    "keep/..hidden",
		"keep/a b/c d.txt": "keep/a b/c d.txt",
	}
	for in, want := range good {
		if got, err := CleanRelPath(in); err != nil || got != want {
			t.Errorf("CleanRelPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", ".", "/", "/etc/passwd", "/workspace/keep/a", "..", "../x", "keep/../..", "keep/../../etc/passwd",
		"a/b/../../../x", "keep/\x00/a", "./..",
	} {
		if got, err := CleanRelPath(in); !errors.Is(err, ErrBadPath) {
			t.Errorf("CleanRelPath(%q) = %q, %v; want ErrBadPath", in, got, err)
		}
	}
}

func TestParseVersion(t *testing.T) {
	if v, ok := ParseVersion("v1.20.3"); !ok || v != [3]int{1, 20, 3} {
		t.Errorf("v1.20.3 = %v, %v", v, ok)
	}
	if v, ok := ParseVersion("0.1.0"); !ok || v != [3]int{0, 1, 0} {
		t.Errorf("0.1.0 = %v, %v", v, ok)
	}
	for _, bad := range []string{"", "dev", "v1.2", "v1.2.3.4", "v1.2.x", "v1.2.3-dirty", "v1.-2.3", "abc1234"} {
		if _, ok := ParseVersion(bad); ok {
			t.Errorf("ParseVersion(%q) parsed", bad)
		}
	}
}
