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

func TestValidListedPath(t *testing.T) {
	for _, ok := range []string{"keep/a", "keep/a b/c.txt", "keep/..hidden", "keep/é.txt"} {
		if !ValidListedPath("keep", ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{
		"keep", "keep/", "keep/../x", "/keep/a", "tmp/a", "keepsake/a", "keep//a", "./keep/a", "keep/a\xff", "", "keep/a\x00b",
		"keep/" + string(make([]byte, MaxPathBytes)),
	} {
		if ValidListedPath("keep", bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCanonicalUUID(t *testing.T) {
	const id = "3f2b8c1e-6d4a-4b7e-9c1d-2a5e8f0b7c64"
	if !CanonicalUUID(id) {
		t.Fatal("a canonical UUID was refused")
	}
	for _, bad := range []string{"3F2B8C1E-6D4A-4B7E-9C1D-2A5E8F0B7C64", "urn:uuid:" + id, "{" + id + "}", "3f2b8c1e6d4a4b7e9c1d2a5e8f0b7c64", id + "/", ""} {
		if CanonicalUUID(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The hash that binds a request id to its request must not depend on key
// order or spacing, which the JSON-RPC library does not preserve, and
// must change with anything that changes what is asked.
func TestReqHashIsCanonical(t *testing.T) {
	a := ReqHash("exec", []byte(`{"session_id":"s","cmd":"a >> b","timeout":3}`))
	b := ReqHash("exec", []byte(`{ "timeout":3, "cmd":"a \u003e\u003e b", "session_id":"s" }`))
	if a != b {
		t.Fatal("the same request hashed differently")
	}
	for name, other := range map[string]string{
		"another command": ReqHash("exec", []byte(`{"session_id":"s","cmd":"a >> c","timeout":3}`)),
		"another session": ReqHash("exec", []byte(`{"session_id":"t","cmd":"a >> b","timeout":3}`)),
		"another method":  ReqHash("write", []byte(`{"session_id":"s","cmd":"a >> b","timeout":3}`)),
		"another number":  ReqHash("exec", []byte(`{"session_id":"s","cmd":"a >> b","timeout":30}`)),
	} {
		if other == a {
			t.Errorf("%s hashed the same", name)
		}
	}
}
