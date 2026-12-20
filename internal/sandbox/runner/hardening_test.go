package runner

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// limitModes are the two ways a sandbox is started: bare, and inside a
// systemd scope. Both must be equally sealed.
func limitModes(t *testing.T) map[string]LimitsMode {
	t.Helper()
	modes := map[string]LimitsMode{"no limits": LimitsOff}
	if err := probeSystemd(); err == nil {
		modes["systemd scope"] = LimitsRequire
	} else {
		t.Logf("NOTE: systemd user scopes are not available here, testing without them only: %v", err)
	}
	return modes
}

// bwrap stays alive as PID 1 of the sandbox, and /proc/1/environ is
// readable there. Whatever environment bwrap was started with is
// therefore visible to sandboxed code: it must be empty, no matter what
// the runner's own environment holds (with `make dev`, Kit's API keys).
func TestSandboxCannotReadRunnerEnvironment(t *testing.T) {
	t.Setenv("KIT_REVIEW_SECRET_ENV", "LEAKED-ENV-VALUE")
	t.Setenv("ANTHROPIC_API_KEY", "LEAKED-ENV-VALUE")
	for name, mode := range limitModes(t) {
		m, s, _ := testManager(t, mode)
		res := run(t, m, s, `cat /proc/1/environ | tr '\0' '\n' | wc -l; echo ---; cat /proc/*/environ 2>/dev/null | tr '\0' '\n'; echo ---; env`)
		if strings.Contains(res.Stdout+res.Stderr, "LEAKED-ENV-VALUE") || strings.Contains(res.Stdout, "KIT_REVIEW_SECRET_ENV") {
			t.Fatalf("%s: the runner's environment is readable in the sandbox:\n%s", name, res.Stdout)
		}
		if first := strings.TrimSpace(strings.SplitN(res.Stdout, "---", 2)[0]); first != "0" {
			t.Fatalf("%s: /proc/1/environ has %s variables, want none:\n%s", name, first, res.Stdout)
		}
		// Nothing but the sandbox's own fixed variables anywhere.
		for line := range strings.SplitSeq(res.Stdout, "\n") {
			k, _, isVar := strings.Cut(line, "=")
			if !isVar {
				continue
			}
			known := k == "PWD" || k == "OLDPWD" || k == "SHLVL" || k == "_"
			for _, kv := range sandboxEnv {
				known = known || kv[0] == k
			}
			if !known {
				t.Errorf("%s: unexpected variable in the sandbox: %s", name, line)
			}
		}
	}
}

// bwrap's command line is readable inside too. Its options name host
// paths (the state directory, the image cache), so they travel on a file
// descriptor instead, and that descriptor is not left open.
func TestSandboxCannotSeeHostPathsOfItsOwnSetup(t *testing.T) {
	for name, mode := range limitModes(t) {
		m, s, state := testManager(t, mode)
		// Regular files only: PID 1's stdio are pipes, and reading
		// those would just wait.
		res := run(t, m, s, `tr '\0' ' ' < /proc/1/cmdline; echo; echo ---; `+
			`for f in /proc/1/fd/*; do [ -f "$f" ] && cat "$f" 2>/dev/null | tr '\0' ' '; done; echo; echo ---; ls -l /proc/1/fd; echo probe-done`)
		if !strings.Contains(res.Stdout, "probe-done") {
			t.Fatalf("%s: the probe did not finish: %+v", name, res)
		}
		if strings.Contains(res.Stdout, state) || strings.Contains(res.Stdout, s.dir) || strings.Contains(res.Stdout, "--bind") {
			t.Fatalf("%s: the sandbox can read host paths from PID 1:\n%s", name, res.Stdout)
		}
		if !strings.Contains(res.Stdout, "--args") {
			t.Fatalf("%s: expected bwrap to take its options from a descriptor; /proc/1/cmdline:\n%s", name, res.Stdout)
		}
	}
}

// A fresh user namespace would hand code in the sandbox a full set of
// capabilities over its own namespaces, which is where kernel bugs are
// reached from. bwrap is told to forbid them.
func TestSandboxCannotCreateUserNamespace(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	res := run(t, m, s, `python3 -c '
import ctypes, os
libc = ctypes.CDLL(None, use_errno=True)
rc = libc.unshare(0x10000000)  # CLONE_NEWUSER
print("unshare rc", rc, "errno", ctypes.get_errno())
'; if command -v unshare >/dev/null; then unshare -U true; echo "tool rc=$?"; unshare -Ur true; echo "tool rc=$?"; fi`)
	if !strings.Contains(res.Stdout, "unshare rc -1") {
		t.Fatalf("a user namespace was created inside the sandbox: %+v", res)
	}
	if strings.Contains(res.Stdout, "tool rc=0") {
		t.Fatalf("unshare(1) made a user namespace inside the sandbox: %+v", res)
	}
}

// The workspace disk budget: no single file can pass it (a kernel limit),
// and a command that adds up to more is killed (a watcher; see disk.go for
// what that does and does not promise).
func TestWorkspaceDiskBudget(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	s.limits = proto.Limits{DiskMB: 20}
	const budget = 20 << 20

	// The reviewer's probe: one dd of 300 MB into the workspace.
	res := run(t, m, s, `dd if=/dev/zero of=/workspace/tmp/big bs=1M count=300 2>&1; echo "dd rc=$?"`)
	fi, err := os.Stat(filepath.Join(s.dir, "tmp", "big"))
	if err != nil {
		t.Fatalf("dd wrote nothing: %+v", res)
	}
	if fi.Size() > budget {
		t.Fatalf("a %d MB file was written into a 20 MB workspace: %+v", fi.Size()>>20, res)
	}
	if strings.Contains(res.Stdout, "dd rc=0") {
		t.Fatalf("dd of 300 MB reported success: %+v", res)
	}
	_ = os.Remove(filepath.Join(s.dir, "tmp", "big"))

	// Many files under the per-file cap: 4 GB if left alone.
	start := time.Now()
	res = run(t, m, s, `i=0; while [ $i -lt 400 ]; do dd if=/dev/zero of=/workspace/keep/f$i bs=1M count=10 2>/dev/null; i=$((i+1)); done; echo finished`)
	if !res.OverDisk || strings.Contains(res.Stdout, "finished") {
		t.Fatalf("a command filled the workspace past its budget and was not stopped: %+v", res)
	}
	if !strings.Contains(res.Stderr, "over its limits") {
		t.Errorf("the result does not say why the command died: %q", res.Stderr)
	}
	used := measure(s.dir, 1<<62, 1<<62).bytes
	t.Logf("budget 20 MB; stopped after %s with %d MB on disk", time.Since(start).Round(time.Millisecond), used>>20)
	if used > 2<<30 {
		t.Fatalf("%d MB were written before the command was stopped", used>>20)
	}

	// Over budget, a write from Kit is refused too.
	if m.roomFor(s, 1024) {
		t.Fatal("roomFor allows a write into a workspace that is over budget")
	}
	// And no further command runs, not even one that would clean up.
	if res = run(t, m, s, `echo ran`); !res.OverDisk || strings.Contains(res.Stdout, "ran") {
		t.Fatalf("a command ran in a workspace that is over budget: %+v", res)
	}
	for _, sub := range []string{"keep", "tmp"} {
		entries, _ := os.ReadDir(filepath.Join(s.dir, sub))
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(s.dir, sub, e.Name()))
		}
	}
	// A directory made unreadable does not hide what is in it.
	run(t, m, s, `mkdir /workspace/keep/hid && dd if=/dev/zero of=/workspace/keep/hid/f bs=1M count=8 2>/dev/null; chmod 000 /workspace/keep/hid`)
	if got := measure(s.dir, 1<<62, 1<<62).bytes; got < 8<<20 {
		t.Fatalf("usage counts %d bytes; the 8 MB in a chmod 000 directory were missed", got)
	}
}

// The free-space floor: when the runner's disk is nearly full, commands
// stop whatever their own budget says.
func TestLowDiskStopsCommands(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	m.diskFloor = 1 << 60 // no disk has this much free
	start := time.Now()
	res := run(t, m, s, `sleep 20; echo finished`)
	if !res.OverDisk || strings.Contains(res.Stdout, "finished") || time.Since(start) > 10*time.Second {
		t.Fatalf("a command kept running on a full disk: %+v after %s", res, time.Since(start))
	}
	if m.roomFor(s, 1) {
		t.Fatal("roomFor allows a write on a full disk")
	}
}

// /tmp in the sandbox is memory. It has a size.
func TestSandboxTmpIsCapped(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	res := run(t, m, s, `df -k /tmp | tail -1 | awk '{print $2}'`)
	if got := strings.TrimSpace(res.Stdout); got != "262144" {
		t.Fatalf("/tmp is %s KiB, want %d: %+v", got, tmpMB<<10, res)
	}
}

// The reviewer's probe: a 20 GB sparse file made changed_files hash for
// ten seconds, and keep hashing after the caller had gone.
func TestChangedFilesDoesNotHashHugeFiles(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep")
	if err := os.MkdirAll(keep, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, size := range map[string]int64{"sparse": 20 << 30, "atcap": proto.MaxFileBytes, "over": proto.MaxFileBytes + 1} {
		f, err := os.Create(filepath.Join(keep, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			t.Skipf("skipping: this filesystem cannot hold a sparse %d byte file: %v", size, err)
		}
		f.Close()
	}
	start := time.Now()
	res, rerr := changedFiles(context.Background(), dir, "keep", nil)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("listing took %s: a huge file was read", took)
	}
	got := map[string]proto.FileInfo{}
	for _, f := range res.Files {
		got[f.Path] = f
	}
	if f := got["keep/sparse"]; !f.Oversize || f.SHA256 != "" || f.Size != 20<<30 {
		t.Errorf("sparse file: %+v", f)
	}
	if f := got["keep/over"]; !f.Oversize || f.SHA256 != "" {
		t.Errorf("file one byte over the cap: %+v", f)
	}
	if f := got["keep/atcap"]; f.Oversize || len(f.SHA256) != 64 || f.Size != proto.MaxFileBytes {
		t.Errorf("file exactly at the cap should be hashed: %+v", f)
	}

	// A caller that has gone stops the walk.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, rerr := changedFiles(ctx, dir, "keep", nil); rerr == nil {
		t.Fatal("changed_files ran to the end for a cancelled caller")
	}
	slow := ctxReader{ctx, strings.NewReader("data")}
	if _, err := io.ReadAll(slow); err == nil {
		t.Fatal("a hash in progress does not stop when its context ends")
	}
}

// The listing through the runner's handler stops when the session closes.
func TestChangedFilesStopsWhenSessionCloses(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	r := &Runner{mgr: m, cancels: map[string]context.CancelFunc{}, log: quietLog()}
	m.close(s.id)
	ctx, done := r.track("req-1")
	defer done()
	stop := context.AfterFunc(s.ctx, done)
	defer stop()
	deadline := time.After(2 * time.Second)
	select {
	case <-ctx.Done():
	case <-deadline:
		t.Fatal("closing the session did not end a listing's context")
	}
}

// A name that is not valid UTF-8 cannot be carried in JSON or named in a
// read. It is reported, escaped and flagged, instead of being mangled into
// a path that looks real and is not.
func TestChangedFilesFlagsUnsyncableNames(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep")
	if err := os.MkdirAll(keep, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bad\xffutf", "fine.txt"} {
		if err := os.WriteFile(filepath.Join(keep, name), []byte("data"), 0o644); err != nil {
			t.Skipf("skipping: this filesystem refuses non-UTF-8 names: %v", err)
		}
	}
	res, rerr := changedFiles(context.Background(), dir, "keep", nil)
	if rerr != nil || len(res.Files) != 2 {
		t.Fatalf("listing: %+v, %v", res, rerr)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var back proto.ChangedFilesResult
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	bad, fine := back.Files[0], back.Files[1]
	if !bad.BadName || bad.Path != `keep/bad\xffutf` || bad.SHA256 != "" || bad.Size != 4 {
		t.Errorf("non-UTF-8 name: %+v", bad)
	}
	if fine.BadName || fine.Path != "keep/fine.txt" || len(fine.SHA256) != 64 {
		t.Errorf("ordinary name: %+v", fine)
	}
}

// Session ids become directory names: only the canonical UUID spelling.
func TestSessionIDMustBeCanonical(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	m.close(s.id)
	id := uuid.NewString()
	for _, bad := range []string{
		strings.ToUpper(id), "urn:uuid:" + id, "{" + id + "}", strings.ReplaceAll(id, "-", ""), id + "/", "../" + id, "",
	} {
		if _, rerr := m.open(context.Background(), proto.SessionOpenParams{SessionID: bad}); rerr == nil {
			m.close(bad)
			t.Errorf("session id %q was accepted", bad)
		}
	}
	if left, _ := os.ReadDir(m.root); len(left) != 0 {
		t.Errorf("refused opens left directories behind: %v", left)
	}
}

// A close that arrives while the session is still being prepared (its
// image downloading) must win: no directory may be created after it.
func TestCloseDuringOpenLeavesNothingBehind(t *testing.T) {
	state := t.TempDir()
	fetching := make(chan struct{})
	images := &imageCache{dir: filepath.Join(state, "images"), fetch: func(ctx context.Context, _ string) (io.ReadCloser, error) {
		close(fetching)
		<-ctx.Done() // a download that only ends when it is cancelled
		return nil, ctx.Err()
	}}
	m, err := newManager(state, &bwrapper{bwrap: "bwrap"}, images, false, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	opened := make(chan error, 1)
	go func() {
		_, rerr := m.open(context.Background(), proto.SessionOpenParams{SessionID: id, Image: "v1", ImageSHA256: strings.Repeat("a", 64)})
		if rerr != nil {
			opened <- rerr
			return
		}
		opened <- nil
	}()
	<-fetching
	m.close(id)
	select {
	case err := <-opened:
		if err == nil {
			t.Fatal("open succeeded for a session that was closed while it opened")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("open did not return after its session was closed")
	}
	if _, err := os.Stat(filepath.Join(m.root, id)); !os.IsNotExist(err) {
		t.Fatalf("the session directory exists after close: %v", err)
	}
	if len(m.ids()) != 0 {
		t.Fatal("the closed session is still registered")
	}
}
