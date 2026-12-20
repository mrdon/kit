package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox/proto"
	"github.com/mrdon/kit/internal/sandbox/runner"
)

// The R1 acceptance path: Kit's handler and a real runner, a single-use
// tenant-scoped token, a session in a real bubblewrap sandbox, a command,
// a file in, a file out, the changed-file listing, and a close that wipes
// the directory.
func TestRunnerEndToEnd(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	r := k.startRunner(c, NewRunner{Name: "office-1"})
	ctx := context.Background()
	runID := uuid.New()

	sess, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID, RunID: runID})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	dir := r.SessionDir(sess.ID())
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("session directory not created on the runner: %v", err)
	}

	res, err := sess.Exec(ctx, `python3 -c 'print(1)'`, 30*time.Second)
	if err != nil || res.ExitCode != 0 || res.Stdout != "1\n" || res.Stderr != "" {
		t.Fatalf("python: %+v, %v", res, err)
	}

	// A file in, used by a command, and a file out.
	if err := sess.WriteFile(ctx, "keep/agent/in.csv", []byte("n\n20\n22\n")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	script := `python3 -c "
rows = open('/workspace/keep/agent/in.csv').read().split()[1:]
open('/workspace/keep/agent/out.txt', 'w').write(str(sum(map(int, rows))))
"; ln -s /etc/passwd /workspace/keep/agent/link`
	if res, err := sess.Exec(ctx, script, 30*time.Second); err != nil || res.ExitCode != 0 {
		t.Fatalf("script: %+v, %v", res, err)
	}
	out, err := sess.ReadFile(ctx, "keep/agent/out.txt")
	if err != nil || string(out) != "42" {
		t.Fatalf("ReadFile = %q, %v", out, err)
	}

	files, err := sess.ChangedFiles(ctx, "keep")
	if err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	got := map[string]agents.SandboxFile{}
	for _, f := range files {
		got[f.Path] = f
	}
	sum := sha256.Sum256([]byte("42"))
	if f := got["keep/agent/out.txt"]; f.SHA256 != hex.EncodeToString(sum[:]) || f.Size != 2 || f.Symlink {
		t.Errorf("out.txt listed as %+v", f)
	}
	if _, ok := got["keep/agent/in.csv"]; !ok {
		t.Errorf("in.csv missing from %+v", files)
	}
	if f := got["keep/agent/link"]; !f.Symlink || f.SHA256 != "" {
		t.Errorf("symlink listed as %+v", f)
	}
	if len(files) != 3 {
		t.Errorf("listing has %d entries, want 3: %+v", len(files), files)
	}

	row, err := getSession(ctx, k.pool, c.TenantID, uuid.MustParse(sess.ID()))
	if err != nil || row == nil || row.Status != statusOpen || row.RunnerID != r.id || row.RunID == nil || *row.RunID != runID {
		t.Fatalf("sandbox_sessions row = %+v, %v", row, err)
	}

	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("session directory survives close: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := sess.Exec(ctx, "true", time.Second); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Exec after Close: %v", err)
	}
	row, _ = getSession(ctx, k.pool, c.TenantID, uuid.MustParse(sess.ID()))
	if row.Status != statusClosed {
		t.Fatalf("row status after close = %q", row.Status)
	}
	if n := k.svc.hub.info(c.TenantID)[r.id].sessions; n != 0 {
		t.Fatalf("runner still counts %d sessions", n)
	}
}

// The security properties, checked through the whole stack rather than on
// the runner alone.
func TestSandboxIsolationThroughKit(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	r := k.startRunner(c, NewRunner{})
	ctx := context.Background()
	sess, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(ctx)

	key := filepath.Join(r.state, "identity.json")
	probe := strings.Join([]string{
		`grep -c : /proc/net/dev`,                  // 1: loopback only
		`ls /home >/dev/null 2>&1; echo home=$?`,   // /home hidden
		`touch /usr/x 2>/dev/null; echo usr=$?`,    // read-only root
		`touch /x 2>/dev/null; echo root=$?`,       //
		`cat ` + key + ` 2>/dev/null; echo key=$?`, // runner key not visible
		`ln -s ` + key + ` /workspace/keep/stolen`, // ...and not reachable by symlink
	}, "; ")
	res, err := sess.Exec(ctx, probe, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1\n", "home=2", "usr=1", "root=1", "key=1"} {
		if !strings.Contains(res.Stdout, want) {
			t.Errorf("probe output lacks %q:\n%s", want, res.Stdout)
		}
	}
	if strings.Contains(res.Stdout, "private_key") {
		t.Fatal("the runner's key was read from inside the sandbox")
	}
	if data, err := sess.ReadFile(ctx, "keep/stolen"); err == nil {
		t.Fatalf("Kit read the runner's key through a planted symlink: %q", data)
	}

	// Paths that leave /workspace are refused before they reach the runner.
	for _, p := range []string{"/etc/passwd", "../x", "keep/../../x", "", "/workspace/keep/a"} {
		if _, err := sess.ReadFile(ctx, p); !errors.Is(err, proto.ErrBadPath) {
			t.Errorf("ReadFile(%q) = %v, want ErrBadPath", p, err)
		}
		if err := sess.WriteFile(ctx, p, []byte("x")); !errors.Is(err, proto.ErrBadPath) {
			t.Errorf("WriteFile(%q) = %v, want ErrBadPath", p, err)
		}
		if _, err := sess.ChangedFiles(ctx, p); !errors.Is(err, proto.ErrBadPath) {
			t.Errorf("ChangedFiles(%q) = %v, want ErrBadPath", p, err)
		}
	}
	if _, err := sess.ReadFile(ctx, "keep/nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file = %v, want fs.ErrNotExist", err)
	}

	// A failing command is a result, ran once, and not on the host.
	marker := filepath.Join(t.TempDir(), "ran-on-host")
	res, err = sess.Exec(ctx, "echo x >> /workspace/tmp/count; touch "+marker+"; exit 3", 30*time.Second)
	if err != nil || res.ExitCode != 3 {
		t.Fatalf("failing command: %+v, %v", res, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the failing command ran on the host")
	}
	if n, _ := sess.ReadFile(ctx, "tmp/count"); string(n) != "x\n" {
		t.Fatalf("failing command ran %q times, want once", n)
	}

	// Timeout: the command is killed and reported, quickly.
	start := time.Now()
	res, err = sess.Exec(ctx, "sleep 60", time.Second)
	if err != nil || !res.TimedOut || time.Since(start) > 15*time.Second {
		t.Fatalf("timeout: %+v, %v after %s", res, err, time.Since(start))
	}
	// Cancel: ending the caller's context kills the command on the runner.
	cctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	_, err = sess.Exec(cctx, "sleep 60; echo late > /workspace/tmp/late", time.Minute)
	cancel()
	if err == nil {
		t.Fatal("cancelled Exec returned no error")
	}
	if res, err := sess.Exec(ctx, "echo still-here", 10*time.Second); err != nil || res.Stdout != "still-here\n" {
		t.Fatalf("session unusable after a cancelled command (it must have been killed): %+v, %v", res, err)
	}
}

func TestNoRunnerOnlineFailsFast(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	start := time.Now()
	_, err := k.svc.Sandbox().Open(context.Background(), agents.SandboxOpenRequest{TenantID: c.TenantID})
	if !errors.Is(err, agents.ErrNoRunner) {
		t.Fatalf("Open with no runner = %v, want ErrNoRunner", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("ErrNoRunner took %s; it must not wait", d)
	}
	// A registered but unconnected runner is no better.
	k.register(c, NewRunner{Name: "asleep"})
	if _, err := k.svc.Sandbox().Open(context.Background(), agents.SandboxOpenRequest{TenantID: c.TenantID}); !errors.Is(err, agents.ErrNoRunner) {
		t.Fatalf("Open with an offline runner = %v, want ErrNoRunner", err)
	}
}

func TestFullRunnerIsBusyNotQueued(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	r := k.startRunner(c, NewRunner{MaxSessions: 1})
	ctx := context.Background()
	first, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID}); !errors.Is(err, agents.ErrRunnersBusy) {
		t.Fatalf("second Open on a full runner = %v, want ErrRunnersBusy", err)
	}
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID})
	if err != nil {
		t.Fatalf("Open after the slot freed: %v", err)
	}
	defer second.Close(ctx)
	if second.ID() == first.ID() {
		t.Fatal("session id reused")
	}
	if _, err := os.Stat(r.SessionDir(first.ID())); !os.IsNotExist(err) {
		t.Fatal("first session's directory survives")
	}
}

// The socket drops; the runner reconnects with backoff. The session is
// held through the drop (phase R3): the same sandbox, the same files, and
// its row still open. New sessions work too.
func TestRunnerReconnects(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	r := k.startRunner(c, NewRunner{})
	ctx := context.Background()
	sess, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.WriteFile(ctx, "kept.txt", []byte("before the drop")); err != nil {
		t.Fatal(err)
	}
	dir := r.SessionDir(sess.ID())
	old := k.svc.hub.get(r.id)
	k.svc.cut(r.id)
	eventually(t, "the runner to reconnect", func() bool {
		cur := k.svc.hub.get(r.id)
		return cur != nil && cur != old && k.isOnline(c, r.id)
	})
	res, err := sess.Exec(ctx, "cat /workspace/kept.txt", 5*time.Second)
	if err != nil || res.Stdout != "before the drop" {
		t.Fatalf("Exec on a session whose socket dropped and came back = %+v, %v", res, err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the session's directory did not survive the drop: %v", err)
	}
	if row, _ := getSession(ctx, k.pool, c.TenantID, uuid.MustParse(sess.ID())); row.Status != statusOpen {
		t.Fatalf("row status = %q, want open", row.Status)
	}
	fresh, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID})
	if err != nil {
		t.Fatalf("Open after reconnect: %v", err)
	}
	if res, err := fresh.Exec(ctx, "echo back", 10*time.Second); err != nil || res.Stdout != "back\n" {
		t.Fatalf("Exec after reconnect: %+v, %v", res, err)
	}
	if err := fresh.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	eventually(t, "the closed session to be wiped on the runner", func() bool {
		_, err := os.Stat(dir)
		return os.IsNotExist(err)
	})
}

func TestPerSessionLimitsReachTheSandbox(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	requireBwrap(t)
	state, id := k.register(c, NewRunner{})
	probe, err := runner.Check("")
	if err != nil || !probe.Limits {
		t.Skipf("skipping: systemd user scopes are not available here: %v", probe)
	}
	k.run(c, state, id, runner.Config{Limits: runner.LimitsRequire})
	if got := k.svc.hub.info(c.TenantID)[id].limits; got != "systemd" {
		t.Fatalf("runner reported limits %q", got)
	}
	ctx := context.Background()
	sess, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(ctx)
	// Default limit is 1 GB; 3 GB must not fit.
	res, err := sess.Exec(ctx, `python3 -c 'a = bytearray(3 * 1024**3); print(len(a))'`, 60*time.Second)
	if err != nil || res.ExitCode == 0 {
		t.Fatalf("a 3 GB allocation fit in the default session: %+v, %v", res, err)
	}
}
