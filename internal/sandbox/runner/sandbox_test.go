package runner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// requireBwrap skips a test on a machine that cannot start a bubblewrap
// sandbox (bwrap missing, or user namespaces blocked).
func requireBwrap(t *testing.T) {
	t.Helper()
	_, err := Check("")
	if errors.Is(err, ErrNotIsolated) {
		t.Fatalf("the sandbox leaks: %v", err) // never a reason to skip
	}
	if err != nil {
		t.Skipf("skipping: no working bubblewrap sandbox here: %v", strings.SplitN(err.Error(), "\n", 2)[0])
	}
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// testManager builds a host-root manager in a temp state dir, with one
// open session.
func testManager(t *testing.T, limits LimitsMode) (*manager, *session, string) {
	t.Helper()
	requireBwrap(t)
	state := t.TempDir()
	bw, err := newBwrapper("", limits)
	if err != nil {
		t.Fatalf("newBwrapper: %v", err)
	}
	m, err := newManager(state, bw, &imageCache{dir: filepath.Join(state, "images")}, true, quietLog())
	if err != nil {
		t.Fatalf("newManager: %v", err)
	}
	t.Cleanup(m.closeAll)
	id := uuid.NewString()
	if _, rerr := m.open(context.Background(), proto.SessionOpenParams{SessionID: id, TTLSeconds: 600}); rerr != nil {
		t.Fatalf("open: %v", rerr)
	}
	s, _ := m.get(id)
	return m, s, state
}

func run(t *testing.T, m *manager, s *session, cmd string) proto.ExecResult {
	t.Helper()
	res, rerr := m.exec(context.Background(), s, cmd, 30*time.Second, nil)
	if rerr != nil {
		t.Fatalf("exec %q: %v", cmd, rerr)
	}
	return res
}

func TestExecRunsPythonAndKeepsStreamsApart(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	res := run(t, m, s, `python3 -c 'print(1)'`)
	if res.ExitCode != 0 || res.Stdout != "1\n" || res.Stderr != "" {
		t.Fatalf("python: %+v", res)
	}
	res = run(t, m, s, `echo out; echo err >&2; exit 7`)
	if res.ExitCode != 7 || res.Stdout != "out\n" || res.Stderr != "err\n" {
		t.Fatalf("streams: %+v", res)
	}
	if res := run(t, m, s, `pwd`); res.Stdout != "/workspace/tmp\n" {
		t.Fatalf("working directory = %q", res.Stdout)
	}
}

func TestSandboxHasNoNetwork(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	res := run(t, m, s, `grep -c : /proc/net/dev`)
	if strings.TrimSpace(res.Stdout) != "1" {
		t.Fatalf("expected loopback only, /proc/net/dev has %q interfaces", strings.TrimSpace(res.Stdout))
	}
	res = run(t, m, s, `python3 -c "import socket; socket.create_connection(('1.1.1.1', 53), 3)"`)
	if res.ExitCode == 0 {
		t.Fatal("a connection out of the sandbox succeeded")
	}
	if !strings.Contains(res.Stderr, "unreachable") {
		t.Fatalf("expected network unreachable, got: %s", res.Stderr)
	}
}

func TestSandboxHidesHomeAndRunnerKey(t *testing.T) {
	m, s, state := testManager(t, LimitsOff)
	key := filepath.Join(state, identityFile)
	if err := os.WriteFile(key, []byte(`{"private_key":"SECRET-KEY-MATERIAL"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	res := run(t, m, s, `ls /home; echo "home=$?"`)
	if !strings.Contains(res.Stdout, "home=2") {
		t.Fatalf("/home is visible: %+v", res)
	}
	// The key by its real host path, the state directory, and a search
	// of everything the sandbox can see outside the read-only /usr.
	res = run(t, m, s, "cat "+key+"; ls "+state+
		"; grep -rs SECRET-KEY-MATERIAL /workspace /tmp /etc 2>/dev/null"+
		"; find / -xdev -name "+identityFile+" -not -path '/usr/*' -not -path '/proc/*' 2>/dev/null; echo done")
	if strings.Contains(res.Stdout, "SECRET-KEY-MATERIAL") || strings.Contains(res.Stdout, identityFile) {
		t.Fatalf("runner key reachable from the sandbox: %s", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "done") {
		t.Fatalf("probe did not finish: %+v", res)
	}
	// Nothing of the runner's environment leaks in either.
	t.Setenv("KIT_RUNNER_TOKEN", "leaky")
	if res := run(t, m, s, `env`); strings.Contains(res.Stdout, "leaky") || strings.Contains(res.Stdout, "KIT_") {
		t.Fatalf("runner environment visible in sandbox: %s", res.Stdout)
	}
}

func TestSandboxRootIsReadOnly(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	for _, p := range []string{"/probe", "/usr/probe", "/etc/probe", "/bin/probe"} {
		res := run(t, m, s, "touch "+p)
		if res.ExitCode == 0 || !strings.Contains(res.Stderr, "Read-only file system") {
			t.Errorf("touch %s: %+v", p, res)
		}
	}
	// /workspace and /tmp are the writable places.
	if res := run(t, m, s, `echo x > /workspace/keep/a && echo y > /tmp/b && echo ok`); res.Stdout != "ok\n" {
		t.Fatalf("workspace not writable: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "keep", "a")); err != nil {
		t.Fatalf("file written in the sandbox is not in the session directory: %v", err)
	}
}

// A command that fails in the sandbox has run exactly once, in the
// sandbox, and is never run again outside it.
func TestFailedCommandIsNeverRetriedOutside(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	marker := filepath.Join(t.TempDir(), "ran-on-host")
	res := run(t, m, s, "echo x >> /workspace/tmp/count; touch "+marker+"; exit 3")
	if res.ExitCode != 3 {
		t.Fatalf("exit = %d, want 3", res.ExitCode)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the command ran on the host")
	}
	count, err := os.ReadFile(filepath.Join(s.dir, "tmp", "count"))
	if err != nil || string(count) != "x\n" {
		t.Fatalf("command ran %q times (err %v), want once", count, err)
	}
}

// With no usable bwrap the command does not run at all: an error, not a
// fallback to the host.
func TestNoBwrapMeansNoExecution(t *testing.T) {
	state := t.TempDir()
	bw := &bwrapper{bwrap: filepath.Join(state, "no-such-bwrap")}
	m, err := newManager(state, bw, &imageCache{}, true, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	if _, rerr := m.open(context.Background(), proto.SessionOpenParams{SessionID: id}); rerr != nil {
		t.Fatal(rerr)
	}
	s, _ := m.get(id)
	marker := filepath.Join(state, "ran-on-host")
	_, rerr := m.exec(context.Background(), s, "touch "+marker, time.Second, nil)
	if rerr == nil || rerr.Code != proto.CodeSandboxFailure {
		t.Fatalf("want sandbox failure, got %v", rerr)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the command ran on the host when the sandbox could not start")
	}
}

func TestExecTimeoutAndCancel(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	start := time.Now()
	res, rerr := m.exec(context.Background(), s, "sleep 30", time.Second, nil)
	if rerr != nil || !res.TimedOut {
		t.Fatalf("timeout: %+v %v", res, rerr)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("timeout took %s", time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	res, rerr = m.exec(ctx, s, "sleep 30", time.Minute, nil)
	if rerr != nil || !res.Canceled || res.TimedOut {
		t.Fatalf("cancel: %+v %v", res, rerr)
	}
}

func TestExecOutputIsCappedAndStreamed(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	var streamed int
	res, rerr := m.exec(context.Background(), s, `head -c 3000000 /dev/zero | tr '\0' a`, 30*time.Second,
		func(stream, data string) {
			if stream == "stdout" {
				streamed += len(data)
			}
		})
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.HasSuffix(res.Stdout, truncatedNote) || len(res.Stdout) != proto.MaxOutputBytes+len(truncatedNote) {
		t.Fatalf("stdout length %d, truncated suffix %v", len(res.Stdout), strings.HasSuffix(res.Stdout, truncatedNote))
	}
	if streamed == 0 || streamed > proto.MaxOutputBytes+64<<10 {
		t.Fatalf("streamed %d bytes", streamed)
	}
}

func TestSessionLimitsThroughSystemd(t *testing.T) {
	requireBwrap(t)
	if err := probeSystemd(); err != nil {
		t.Skipf("skipping: systemd user scopes are not available here: %v", err)
	}
	m, s, _ := testManager(t, LimitsRequire)
	s.limits = proto.Limits{MemoryMB: 64, Pids: 32, CPUs: 1}
	res := run(t, m, s, `python3 -c 'a = bytearray(400 * 1024 * 1024); print(len(a))'`)
	if res.ExitCode == 0 {
		t.Fatalf("a 400 MB allocation fit in a 64 MB session: %+v", res)
	}
	res = run(t, m, s, `for i in $(seq 1 200); do sleep 5 & done 2>&1; echo spawned`)
	if !strings.Contains(res.Stdout+res.Stderr, "fork") && !strings.Contains(res.Stdout+res.Stderr, "Resource temporarily unavailable") {
		t.Fatalf("200 processes fit in a 32-process session: %+v", res)
	}
}

func TestSessionCloseWipesDirectory(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	// A directory the sandbox made unreadable must still be wiped.
	run(t, m, s, `mkdir -p /workspace/keep/locked/in && echo x > /workspace/keep/locked/in/f && chmod 000 /workspace/keep/locked`)
	m.close(s.id)
	if _, err := os.Stat(s.dir); !os.IsNotExist(err) {
		t.Fatalf("session directory still exists after close: %v", err)
	}
	if _, rerr := m.get(s.id); rerr == nil || rerr.Code != proto.CodeNoSession {
		t.Fatalf("closed session still known: %v", rerr)
	}
	m.close(s.id) // closing twice is harmless
}

func TestSessionTTLAndBusy(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	// max is 1 and one session is open.
	_, rerr := m.open(context.Background(), proto.SessionOpenParams{SessionID: uuid.NewString()})
	if rerr == nil || rerr.Code != proto.CodeBusy {
		t.Fatalf("want busy, got %v", rerr)
	}
	if _, rerr := m.open(context.Background(), proto.SessionOpenParams{SessionID: "../escape"}); rerr == nil {
		t.Fatal("a non-UUID session id was accepted")
	}
	m.close(s.id)
	id := uuid.NewString()
	if _, rerr := m.open(context.Background(), proto.SessionOpenParams{SessionID: id, TTLSeconds: 1}); rerr != nil {
		t.Fatal(rerr)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, rerr := m.get(id); rerr != nil {
			if _, err := os.Stat(filepath.Join(m.root, id)); !os.IsNotExist(err) {
				t.Fatalf("expired session's directory survives: %v", err)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("session outlived its TTL")
}

func TestImageModeNeedsAnImage(t *testing.T) {
	state := t.TempDir()
	m, err := newManager(state, &bwrapper{bwrap: "bwrap"}, &imageCache{dir: state}, false, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	_, rerr := m.open(context.Background(), proto.SessionOpenParams{SessionID: uuid.NewString()})
	if rerr == nil || rerr.Code != proto.CodeSandboxFailure || !strings.Contains(rerr.Message, "--host-root") {
		t.Fatalf("an image-mode runner opened a session with no image: %v", rerr)
	}
	if len(m.ids()) != 0 {
		t.Fatal("failed open left a session behind")
	}
}
