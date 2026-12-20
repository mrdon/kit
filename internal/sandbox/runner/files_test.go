package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestFilesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if rerr := writeFile(dir, "keep/agent/x.csv", b64("a,b\n1,2\n")); rerr != nil {
		t.Fatalf("write: %v", rerr)
	}
	res, rerr := readFile(dir, "keep/agent/x.csv")
	if rerr != nil || res.Data != b64("a,b\n1,2\n") {
		t.Fatalf("read: %v %v", res, rerr)
	}
	if _, rerr := readFile(dir, "keep/missing"); rerr == nil || rerr.Code != proto.CodeNotFound {
		t.Fatalf("missing file: %v", rerr)
	}
}

func TestFilesRejectEscapingPaths(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(filepath.Dir(dir), "outside-"+filepath.Base(dir))
	t.Cleanup(func() { os.Remove(outside) })
	for _, p := range []string{"", "/etc/passwd", "../" + filepath.Base(outside), "a/../../x", "..", ".", "a\x00b", "/workspace/keep/x"} {
		if _, rerr := readFile(dir, p); rerr == nil || rerr.Code != proto.CodeBadPath {
			t.Errorf("read %q: want bad path, got %v", p, rerr)
		}
		if rerr := writeFile(dir, p, b64("x")); rerr == nil || rerr.Code != proto.CodeBadPath {
			t.Errorf("write %q: want bad path, got %v", p, rerr)
		}
		if _, rerr := changedFiles(context.Background(), dir, p, nil); rerr == nil || rerr.Code != proto.CodeBadPath {
			t.Errorf("list %q: want bad path, got %v", p, rerr)
		}
	}
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("a write escaped the session directory")
	}
}

// Code in the sandbox controls the session directory. A symlink it plants
// there must not let Kit's read or write reach a host file such as the
// runner's key.
func TestFilesDoNotFollowSymlinksOut(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(t.TempDir(), "identity.json")
	if err := os.WriteFile(secret, []byte("PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "keep", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(secret), filepath.Join(dir, "keep", "dirlink")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"keep/link", "keep/dirlink/identity.json"} {
		if res, rerr := readFile(dir, p); rerr == nil {
			t.Fatalf("read through %s returned %q", p, res.Data)
		}
		if rerr := writeFile(dir, p, b64("OVERWRITTEN")); rerr == nil {
			t.Fatalf("write through %s succeeded", p)
		}
	}
	if rerr := writeFile(dir, "keep/dirlink/new", b64("x")); rerr == nil {
		t.Fatal("write into a directory symlinked out succeeded")
	}
	if got, _ := os.ReadFile(secret); string(got) != "PRIVATE" {
		t.Fatalf("host file was modified: %q", got)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(secret), "new")); err == nil {
		t.Fatal("a file was created outside the session directory")
	}
}

func TestFilesRefuseSpecialFilesWithoutHanging(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Skipf("skipping: cannot create a FIFO here: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, rerr := readFile(dir, "pipe"); rerr == nil {
			t.Error("reading a FIFO succeeded")
		}
		if rerr := writeFile(dir, "pipe", b64("x")); rerr == nil {
			t.Error("writing a FIFO succeeded")
		}
		if _, rerr := readFile(dir, "."); rerr == nil {
			t.Error("reading a directory succeeded")
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("file access hung on a FIFO")
	}
}

func TestFilesSizeCap(t *testing.T) {
	dir := t.TempDir()
	big := bytes.Repeat([]byte{'a'}, proto.MaxFileBytes+1)
	if rerr := writeFile(dir, "big", base64.StdEncoding.EncodeToString(big)); rerr == nil || rerr.Code != proto.CodeTooLarge {
		t.Fatalf("oversized write: %v", rerr)
	}
	if err := os.WriteFile(filepath.Join(dir, "big"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, rerr := readFile(dir, "big"); rerr == nil || rerr.Code != proto.CodeTooLarge {
		t.Fatalf("oversized read: %v", rerr)
	}
}

func TestChangedFiles(t *testing.T) {
	dir := t.TempDir()
	for p, body := range map[string]string{"keep/a.txt": "alpha", "keep/sub/b.txt": "beta", "tmp/skip": "no"} {
		if rerr := writeFile(dir, p, b64(body)); rerr != nil {
			t.Fatal(rerr)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "keep", "evil")); err != nil {
		t.Fatal(err)
	}
	_ = syscall.Mkfifo(filepath.Join(dir, "keep", "pipe"), 0o644)
	res, rerr := changedFiles(context.Background(), dir, "keep", nil)
	if rerr != nil {
		t.Fatal(rerr)
	}
	got := map[string]proto.FileInfo{}
	for _, f := range res.Files {
		got[f.Path] = f
	}
	sum := sha256.Sum256([]byte("alpha"))
	if a := got["keep/a.txt"]; a.SHA256 != hex.EncodeToString(sum[:]) || a.Size != 5 || a.Symlink {
		t.Errorf("keep/a.txt = %+v", a)
	}
	if _, ok := got["keep/sub/b.txt"]; !ok {
		t.Error("nested file missing")
	}
	if e := got["keep/evil"]; !e.Symlink || e.SHA256 != "" {
		t.Errorf("symlink not flagged, or was followed: %+v", e)
	}
	if len(got) != 3 {
		t.Errorf("listing = %+v, want exactly the two files and the symlink", got)
	}
	if res, rerr := changedFiles(context.Background(), dir, "nothing-here", nil); rerr != nil || len(res.Files) != 0 {
		t.Errorf("missing directory: %v %v", res, rerr)
	}
}
