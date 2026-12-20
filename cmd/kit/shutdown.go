package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox"
)

// Shutdown budgets. Kit must be given at least httpDrain to stop
// (Dokku's stop timeout; docs/agent-sandbox-operations.md): saving runs
// happens inside it, alongside the HTTP drain.
const (
	httpDrain = 30 * time.Second
	// runSave bounds saving and handing off the agent runs that have a
	// sandbox open. A run that does not make it is not lost: its sandbox
	// stays on its runner, and the next process resumes it once the
	// scheduler finds the run abandoned.
	runSave = 25 * time.Second
)

// stopGate lets shutdown stop the scheduler claiming new work without
// touching how it claims: it sits over the deploy fence the scheduler
// already gates on.
type stopGate struct {
	inner   interface{ Active() bool }
	stopped atomic.Bool
}

func (g *stopGate) Active() bool {
	return !g.stopped.Load() && (g.inner == nil || g.inner.Active())
}

// claimGate is the scheduler's gate for this process.
var claimGate = &stopGate{}

// over sets the gate this one sits over and returns it.
func (g *stopGate) over(inner interface{ Active() bool }) *stopGate {
	g.inner = inner
	return g
}

// shutdownSteps are what a clean shutdown does, as functions so the order
// and the waiting can be tested without a server.
type shutdownSteps struct {
	stopClaiming func()                          // no new jobs
	drainSandbox func()                          // no new sandbox sessions
	saveRuns     func(ctx context.Context) int   // save keep/ and hand runs off; blocks
	stopHTTP     func(ctx context.Context) error // drain requests; blocks
}

func productionSteps(server *http.Server) shutdownSteps {
	return shutdownSteps{
		stopClaiming: func() { claimGate.stopped.Store(true) },
		drainSandbox: sandbox.Drain,
		saveRuns:     agents.Shutdown,
		stopHTTP:     server.Shutdown,
	}
}

// awaitShutdown blocks until a stop signal, then shuts down cleanly and
// returns only when that is done: main must not return, and so exit,
// before runs have saved their files.
func awaitShutdown(ctx context.Context, sig <-chan os.Signal, steps shutdownSteps) {
	<-sig
	slog.Info("shutting down")
	gracefulShutdown(ctx, steps)
	slog.Info("shutdown complete")
}

// gracefulShutdown stops taking work, then, at the same time, drains
// HTTP and saves the agent runs that have a sandbox open: each saves its
// keep/ folder through sync-back and hands its sandbox on. Runner
// connections stay up throughout; they are dropped, and remaining leases
// released, by sandbox.Shutdown when main returns.
func gracefulShutdown(ctx context.Context, steps shutdownSteps) {
	steps.stopClaiming()
	steps.drainSandbox()

	var wg sync.WaitGroup
	wg.Go(func() {
		sctx, cancel := context.WithTimeout(ctx, runSave)
		defer cancel()
		if n := steps.saveRuns(sctx); n > 0 {
			slog.Info("agent runs saved and handed off", "runs", n)
		}
	})
	wg.Go(func() {
		hctx, cancel := context.WithTimeout(ctx, httpDrain)
		defer cancel()
		if err := steps.stopHTTP(hctx); err != nil {
			slog.Error("shutdown error", "error", err)
		}
	})
	wg.Wait()
}
