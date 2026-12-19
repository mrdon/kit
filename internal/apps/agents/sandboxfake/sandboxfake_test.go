package sandboxfake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents"
)

func TestSandbox_SessionLifecycle(t *testing.T) {
	ctx := context.Background()
	fake := New(t)

	req := agents.SandboxOpenRequest{TenantID: uuid.New(), RunID: uuid.New(), TTL: time.Minute}
	s, err := fake.Open(ctx, req)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if s.ID() == "" {
		t.Error("session needs an id")
	}
	if got := fake.Opened(); len(got) != 1 || got[0] != req {
		t.Errorf("Opened() = %+v, want the request", got)
	}

	// Exec runs in tmp/, keeps stdout and stderr apart, and a failing
	// command is a result rather than an error.
	res, err := s.Exec(ctx, `basename "$PWD"; echo oops >&2; exit 3`, 5*time.Second)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if strings.TrimSpace(res.Stdout) != "tmp" || strings.TrimSpace(res.Stderr) != "oops" || res.ExitCode != 3 || res.TimedOut {
		t.Errorf("exec result = %+v", res)
	}

	// Files written by a command are readable through the session, and
	// the other way round.
	if _, err := s.Exec(ctx, `printf hello > ../keep/a.txt`, 5*time.Second); err != nil {
		t.Fatalf("exec write: %v", err)
	}
	if data, err := s.ReadFile(ctx, "keep/a.txt"); err != nil || string(data) != "hello" {
		t.Errorf("ReadFile = %q, %v", data, err)
	}
	if err := s.WriteFile(ctx, "keep/sub/b.txt", []byte("world")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if res, _ := s.Exec(ctx, `cat ../keep/sub/b.txt`, 5*time.Second); res.Stdout != "world" {
		t.Errorf("command reading a written file: %+v", res)
	}
	if _, err := s.Exec(ctx, `ln -s a.txt ../keep/link`, 5*time.Second); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	files, err := s.ChangedFiles(ctx, "keep")
	if err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	sum := sha256.Sum256([]byte("hello"))
	want := map[string]agents.SandboxFile{
		"keep/a.txt":     {Path: "keep/a.txt", SHA256: hex.EncodeToString(sum[:]), Size: 5},
		"keep/link":      {Path: "keep/link", Symlink: true},
		"keep/sub/b.txt": {Path: "keep/sub/b.txt", Size: 5},
	}
	if len(files) != len(want) {
		t.Fatalf("ChangedFiles = %+v, want %d entries", files, len(want))
	}
	for _, f := range files {
		w, ok := want[f.Path]
		switch {
		case !ok:
			t.Errorf("unexpected file %q", f.Path)
		case f.Symlink != w.Symlink:
			t.Errorf("%s: Symlink = %v", f.Path, f.Symlink)
		case !f.Symlink && (f.Size != w.Size || len(f.SHA256) != 64):
			t.Errorf("%s: size %d sha %q", f.Path, f.Size, f.SHA256)
		case w.SHA256 != "" && f.SHA256 != w.SHA256:
			t.Errorf("%s: sha = %s, want %s", f.Path, f.SHA256, w.SHA256)
		}
	}
	if none, err := s.ChangedFiles(ctx, "nope"); err != nil || len(none) != 0 {
		t.Errorf("ChangedFiles on a missing dir = %v, %v; want empty", none, err)
	}

	// Close wipes the workspace, is safe twice, and ends the session.
	dir := filepath.Join(fake.Root(), s.ID())
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Errorf("second close: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("workspace should be wiped, stat err = %v", err)
	}
	if _, err := s.Exec(ctx, "true", time.Second); err == nil {
		t.Error("exec after close should fail")
	}
	if _, err := s.ReadFile(ctx, "keep/a.txt"); err == nil {
		t.Error("read after close should fail")
	}
}

func TestSandbox_RejectsEscapingPathsTimesOutAndGoesOffline(t *testing.T) {
	ctx := context.Background()
	fake := New(t)
	s, err := fake.Open(ctx, agents.SandboxOpenRequest{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close(ctx) }()

	outside := filepath.Join(fake.Root(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatalf("seeding: %v", err)
	}
	for _, p := range []string{"/etc/passwd", outside, "../outside.txt", "keep/../../outside.txt", ""} {
		if _, err := s.ReadFile(ctx, p); err == nil {
			t.Errorf("ReadFile(%q) should be refused", p)
		}
		if err := s.WriteFile(ctx, p, []byte("x")); err == nil {
			t.Errorf("WriteFile(%q) should be refused", p)
		}
		if _, err := s.ChangedFiles(ctx, p); err == nil {
			t.Errorf("ChangedFiles(%q) should be refused", p)
		}
	}
	if data, _ := os.ReadFile(outside); string(data) != "secret" {
		t.Error("a refused write changed a file outside the workspace")
	}

	start := time.Now()
	res, err := s.Exec(ctx, "sleep 5", 200*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || !res.TimedOut {
		t.Errorf("timeout: res=%+v err=%v, want TimedOut and a deadline error", res, err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("a timed-out command should be killed promptly, took %s", time.Since(start))
	}

	fake.Offline = true
	if _, err := fake.Open(ctx, agents.SandboxOpenRequest{}); !errors.Is(err, agents.ErrNoRunner) {
		t.Errorf("offline Open: err = %v, want agents.ErrNoRunner", err)
	}
}

// The fake flags what the real runner flags: a file over the transfer cap
// and a name that isn't valid UTF-8 are listed, marked, and can't be read.
func TestSandbox_FlagsOversizeAndUnsyncableFiles(t *testing.T) {
	f := New(t)
	f.MaxFileBytes = 10
	ctx := context.Background()
	sess, err := f.Open(ctx, agents.SandboxOpenRequest{TenantID: uuid.New()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if f.Live() != 1 {
		t.Errorf("Live = %d, want 1", f.Live())
	}
	res, err := sess.Exec(ctx, `mkdir -p ../keep && printf small > ../keep/ok && printf 'way too large' > ../keep/big && printf x > "$(printf '../keep/bad\377name')"`, 0)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Exec: %+v, %v", res, err)
	}
	files, err := sess.ChangedFiles(ctx, "keep")
	if err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	got := map[string]agents.SandboxFile{}
	for _, file := range files {
		got[file.Path] = file
	}
	if len(files) != 3 || got["keep/ok"].Oversize || got["keep/ok"].SHA256 == "" {
		t.Fatalf("listing = %+v", files)
	}
	if big := got["keep/big"]; !big.Oversize || big.SHA256 != "" || big.Size != 13 {
		t.Errorf("oversize entry = %+v, want flagged with its size and no hash", big)
	}
	var bad *agents.SandboxFile
	for i := range files {
		if files[i].Unsyncable {
			bad = &files[i]
		}
	}
	if bad == nil || bad.SHA256 != "" {
		t.Errorf("a name that is not UTF-8 should be flagged unsyncable: %+v", files)
	}
	if _, err := sess.ReadFile(ctx, "keep/big"); err == nil {
		t.Error("an oversize file was read back")
	}
	// A read-only directory must not stop the session from being destroyed.
	if _, err := sess.Exec(ctx, "chmod -R a-w ../keep", 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close with a read-only directory: %v", err)
	}
	if f.Live() != 0 {
		t.Errorf("Live = %d after Close, want 0", f.Live())
	}
}
