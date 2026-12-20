package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

const (
	defaultExecTimeout = 2 * time.Minute
	maxExecTimeout     = time.Hour
	truncatedNote      = "\n[output truncated at 1 MiB]\n"
)

// outputFunc receives live output chunks; stream is "stdout" or "stderr".
type outputFunc func(stream, data string)

// capBuffer keeps the first MaxOutputBytes and drops the rest, so a
// runaway command cannot exhaust the runner's memory.
type capBuffer struct {
	buf       bytes.Buffer
	truncated bool
}

func (c *capBuffer) add(p []byte) {
	room := proto.MaxOutputBytes - c.buf.Len()
	if room <= 0 {
		c.truncated = c.truncated || len(p) > 0
		return
	}
	if len(p) > room {
		p = p[:room]
		c.truncated = true
	}
	c.buf.Write(p)
}

func (c *capBuffer) String() string {
	if c.truncated {
		return c.buf.String() + truncatedNote
	}
	return c.buf.String()
}

// pump copies one pipe into its buffer and to the live output callback.
func pump(r io.Reader, stream string, into *capBuffer, out outputFunc) {
	chunk := make([]byte, 32<<10)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			wasFull := into.truncated
			into.add(chunk[:n])
			if out != nil && !wasFull {
				out(stream, string(chunk[:n]))
			}
		}
		if err != nil {
			return
		}
	}
}

// diskWatch tells runSandboxed which directory to hold to which budget.
// A zero value watches nothing.
type diskWatch struct {
	dir        string
	budget     int64 // bytes under dir
	maxEntries int64 // files and directories under dir
	floor      int64 // bytes free on its filesystem
	inodeFloor int64 // inodes free on its filesystem
	mb         int   // the budget as the user knows it, for the message
	// held, when set, counts deleted files the sandbox still holds open.
	held func(dir string) int64
}

// Reasons a command is killed.
const (
	killTimeout = "timeout"
	killCancel  = "cancel"
	killDisk    = "disk"
)

// runSandboxed starts cmd, which is always a sandbox built by
// bwrapper.command, and waits for it. A non-zero exit is a result. An
// error means the sandbox could not be started at all; the command has
// then not run anywhere, and it is never retried outside the sandbox.
func runSandboxed(ctx context.Context, cmd *sandboxCmd, timeout time.Duration, disk diskWatch, out outputFunc) (proto.ExecResult, error) {
	defer cmd.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return proto.ExecResult{}, errors.New("opening stdout: " + err.Error())
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return proto.ExecResult{}, errors.New("opening stderr: " + err.Error())
	}
	// Its own process group, so a kill reaches systemd-run and bwrap
	// alike; the sandbox's PID namespace dies with bwrap.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return proto.ExecResult{}, errors.New("starting sandbox: " + err.Error())
	}
	cmd.Close()

	var outBuf, errBuf capBuffer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pump(stdout, "stdout", &outBuf, out) }()
	go func() { defer wg.Done(); pump(stderr, "stderr", &errBuf, out) }()

	done := make(chan struct{})
	reason := make(chan [2]string, 1)
	go func() {
		why, over := waitForKill(ctx, done, timeout, disk)
		if why != "" {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		reason <- [2]string{why, over}
	}()

	wg.Wait()
	waitErr := cmd.Wait()
	close(done)
	got := <-reason
	why, over := got[0], got[1]

	res := proto.ExecResult{
		ExitCode: exitCode(waitErr),
		Stdout:   outBuf.String(),
		Stderr:   errBuf.String(),
		TimedOut: why == killTimeout,
		Canceled: why == killCancel,
		OverDisk: why == killDisk,
	}
	disk.afterExit(&res, over)
	return res, nil
}

// afterExit says in the result what the budget did to the command, and
// measures what a command left behind: one shorter than a poll was never
// measured while it ran.
func (w diskWatch) afterExit(res *proto.ExecResult, over string) {
	switch {
	case res.OverDisk:
		res.Stderr += w.note("killed", over)
	case w.dir != "":
		if over := w.overBudget(0); over != "" {
			res.OverDisk = true
			res.Stderr += w.note("finished, but", over)
		}
	}
}

// waitForKill blocks until the command ends (returning "") or must be
// killed, and says why; for a disk kill, also what was over.
func waitForKill(ctx context.Context, done <-chan struct{}, timeout time.Duration, disk diskWatch) (why, over string) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var poll <-chan time.Time
	if disk.dir != "" {
		t := time.NewTicker(diskPoll)
		defer t.Stop()
		poll = t.C
	}
	for {
		select {
		case <-done:
			return "", ""
		case <-timer.C:
			return killTimeout, ""
		case <-ctx.Done():
			return killCancel, ""
		case <-poll:
			if over := disk.overBudget(0); over != "" {
				return killDisk, over
			}
		}
	}
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return -1
}

func clampTimeout(seconds int) time.Duration {
	d := time.Duration(seconds) * time.Second
	if d <= 0 {
		return defaultExecTimeout
	}
	return min(d, maxExecTimeout)
}
