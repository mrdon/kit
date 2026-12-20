// Package sandboxtest starts a real sandbox stack for another package's
// tests: Kit's runner endpoints on a local HTTP server and a real
// kit-runner, in-process, running commands in real bubblewrap sandboxes.
// Nothing is faked except that the runner shares the test's process and
// uses the host's root filesystem (as `make dev-runner` does) instead of
// a root image.
//
// Like sandboxfake it takes a testing.TB, so it can only be built by a
// test and never reaches the production binary.
package sandboxtest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox"
	"github.com/mrdon/kit/internal/sandbox/runner"
	"github.com/mrdon/kit/internal/services"
)

// RequireBwrap skips the test on a machine that cannot start a
// bubblewrap sandbox, saying so. A sandbox that starts but leaks is a
// failure, never a skip.
func RequireBwrap(tb testing.TB) {
	tb.Helper()
	_, err := runner.Check("")
	if errors.Is(err, runner.ErrNotIsolated) {
		tb.Fatalf("the sandbox leaks: %v", err)
	}
	if err != nil {
		tb.Skipf("SKIPPED, NOT RUN: no working bubblewrap sandbox on this machine: %v", strings.SplitN(err.Error(), "\n", 2)[0])
	}
}

// Stack is a running Kit-side service with one connected runner.
type Stack struct {
	// Sandbox is the runner-backed implementation agent runs use.
	Sandbox agents.Sandbox
	// Runner is the in-process runner, for a test that wants to look at
	// a session's directory on the "machine".
	Runner *runner.Runner
	// Redis reports whether runner presence went through a real Redis.
	Redis bool

	tb       testing.TB
	pool     *pgxpool.Pool
	presence sandbox.Presence
	opts     sandbox.Options
	svc      *sandbox.Service
	handler  *atomic.Pointer[http.Handler]
	halted   []*sandbox.Service
	stop     func() // stops the runner
}

// Cut drops the runner's connection, as a network blip or a proxy
// restart does. The runner reconnects on its own within a moment.
func (st *Stack) Cut() { st.svc.CutAll() }

// StopRunner stops the runner for good: its sessions are gone, and Kit
// finds out when the grace period ends.
func (st *Stack) StopRunner() { st.stop() }

// Redeploy replaces the Kit process: the service stops the way a killed
// process does (crash: nothing saved or released, its calls never
// return) or shuts down cleanly, and a new one serves the same URL
// against the same database, presence and runner. It returns the new
// process's Sandbox.
func (st *Stack) Redeploy(crash bool) agents.Sandbox {
	st.tb.Helper()
	if crash {
		st.svc.Halt()
		st.halted = append(st.halted, st.svc)
	} else {
		st.svc.Close()
	}
	st.svc = sandbox.New(st.pool, st.presence, st.opts)
	st.serve()
	st.Sandbox = st.svc.Sandbox()
	return st.Sandbox
}

// ReleaseHalted lets the calls left blocked in "killed" processes return.
func (st *Stack) ReleaseHalted() {
	for _, svc := range st.halted {
		svc.ReleaseHalted()
	}
}

func (st *Stack) serve() {
	mux := http.NewServeMux()
	st.svc.Routes(mux)
	var h http.Handler = mux
	st.handler.Store(&h)
}

// Options vary the stack.
type Options struct {
	// Limits runs the runner as an installed one runs: every command in
	// a systemd user scope with memory, CPU and process caps, and a
	// refusal to start without them. The test is skipped, saying so,
	// where systemd user scopes are not available.
	Limits bool
	// MaxSessions is the runner's slot count; zero means the default.
	MaxSessions int
	// Grace, LeaseTTL and ReattachWait shorten the R3 timings (see
	// sandbox.Options); zero means the production values.
	Grace, LeaseTTL, ReattachWait time.Duration
}

// Start brings up the stack for one tenant and waits until a session can
// be opened. admin must be an admin caller of that tenant. It skips the
// test when bubblewrap is unavailable. The runner has no per-session
// limits (see StartWith for one that does).
func Start(tb testing.TB, pool *pgxpool.Pool, admin *services.Caller) *Stack {
	tb.Helper()
	return StartWith(tb, pool, admin, Options{})
}

// StartWith is Start with options.
func StartWith(tb testing.TB, pool *pgxpool.Pool, admin *services.Caller, o Options) *Stack {
	tb.Helper()
	RequireBwrap(tb)
	limits := limitsMode(tb, o)
	presence, viaRedis := presenceFor(tb)

	st := &Stack{tb: tb, pool: pool, presence: presence, Redis: viaRedis, handler: &atomic.Pointer[http.Handler]{}}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*st.handler.Load()).ServeHTTP(w, r)
	}))
	url := "http://" + srv.Listener.Addr().String()
	st.opts = sandbox.Options{
		BaseURL: url, PingInterval: 300 * time.Millisecond,
		Grace: o.Grace, LeaseTTL: o.LeaseTTL, ReattachWait: o.ReattachWait,
	}
	svc := sandbox.New(pool, presence, st.opts)
	st.svc = svc
	st.serve()
	srv.Start()
	tb.Cleanup(func() {
		st.ReleaseHalted()
		st.svc.Close()
		srv.Close()
	})

	ctx := context.Background()
	reg, err := svc.CreateRegistrationToken(ctx, admin, sandbox.NewRunner{Name: "test-runner", MaxSessions: o.MaxSessions})
	if err != nil {
		tb.Fatalf("creating registration token: %v", err)
	}
	st.Sandbox = svc.Sandbox()
	st.Runner, st.stop = startRunner(tb, url, reg.Token, limits)
	st.waitReady(tb, admin)
	return st
}

// startRunner registers and runs an in-process runner, and returns it
// with the function that stops it.
func startRunner(tb testing.TB, url, token string, limits runner.LimitsMode) (*runner.Runner, func()) {
	tb.Helper()
	ctx := context.Background()
	state := tb.TempDir()
	if _, err := runner.Register(ctx, runner.RegisterOptions{
		StateDir: state, URL: url, Token: token, Version: "v0.0.0-test",
	}); err != nil {
		tb.Fatalf("registering runner: %v", err)
	}
	r, err := runner.New(runner.Config{
		StateDir: state, HostRoot: true, Version: "v0.0.0-test", Limits: limits,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		BackoffMin: 50 * time.Millisecond, BackoffMax: 200 * time.Millisecond,
	})
	if err != nil {
		tb.Fatalf("starting runner: %v", err)
	}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		_ = r.Run(rctx)
		close(done)
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	}
	tb.Cleanup(stop)
	return r, stop
}

// limitsMode is the runner's limits setting for the options, skipping
// the test where required limits cannot be had.
func limitsMode(tb testing.TB, o Options) runner.LimitsMode {
	tb.Helper()
	if !o.Limits {
		return runner.LimitsOff
	}
	res, err := runner.Check("")
	if err != nil || !res.Limits {
		note := "unknown reason"
		if res != nil {
			note = res.LimitsNote
		}
		tb.Skipf("SKIPPED, NOT RUN: per-session limits need systemd user scopes, which are not available here: %s", note)
	}
	return runner.LimitsRequire
}

// waitReady opens and closes one session: the runner is connected and
// its sandbox works.
func (st *Stack) waitReady(tb testing.TB, admin *services.Caller) {
	tb.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(15 * time.Second)
	for {
		sess, err := st.Sandbox.Open(ctx, agents.SandboxOpenRequest{TenantID: admin.TenantID})
		if err == nil {
			if err := sess.Close(ctx); err != nil {
				tb.Fatalf("closing probe session: %v", err)
			}
			return
		}
		waiting := errors.Is(err, agents.ErrNoRunner) || errors.Is(err, agents.ErrRunnersBusy)
		if !waiting || time.Now().After(deadline) {
			tb.Fatalf("the test runner never became usable: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// presenceFor uses Redis as production does when $REDIS_URL answers,
// else the in-memory presence dev uses.
func presenceFor(tb testing.TB) (sandbox.Presence, bool) {
	tb.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		return sandbox.NewMemoryPresence(), false
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		return sandbox.NewMemoryPresence(), false
	}
	rdb := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return sandbox.NewMemoryPresence(), false
	}
	tb.Cleanup(func() { _ = rdb.Close() })
	return sandbox.NewRedisPresence(rdb), true
}
