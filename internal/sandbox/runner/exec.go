package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

// runSandboxed starts cmd, which is always a bwrap (or systemd-run bwrap)
// command line, and waits for it. A non-zero exit is a result. An error
// means the sandbox could not be started at all; the command has then not
// run anywhere, and it is never retried outside the sandbox.
func runSandboxed(ctx context.Context, cmd *exec.Cmd, timeout time.Duration, out outputFunc) (proto.ExecResult, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return proto.ExecResult{}, fmt.Errorf("opening stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return proto.ExecResult{}, fmt.Errorf("opening stderr: %w", err)
	}
	// Its own process group, so a kill reaches systemd-run and bwrap
	// alike; the sandbox's PID namespace dies with bwrap.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return proto.ExecResult{}, fmt.Errorf("starting sandbox: %w", err)
	}

	var outBuf, errBuf capBuffer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pump(stdout, "stdout", &outBuf, out) }()
	go func() { defer wg.Done(); pump(stderr, "stderr", &errBuf, out) }()

	done := make(chan struct{})
	reason := make(chan string, 1)
	go func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		why := ""
		select {
		case <-done:
			reason <- why
			return
		case <-timer.C:
			why = "timeout"
		case <-ctx.Done():
			why = "cancel"
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		reason <- why
	}()

	wg.Wait()
	waitErr := cmd.Wait()
	close(done)
	why := <-reason

	res := proto.ExecResult{
		ExitCode: exitCode(waitErr),
		Stdout:   outBuf.String(),
		Stderr:   errBuf.String(),
		TimedOut: why == "timeout",
		Canceled: why == "cancel",
	}
	return res, nil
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
