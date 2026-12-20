package agents

// Graceful shutdown (docs/agent-sandbox.md, section 2). When Kit is told
// to stop, each run that has a sandbox open saves its keep/ folder
// through sync-back, with every check sync-back always applies, and lets
// go of the sandbox without destroying it. The run stays 'running' and
// its job goes back to the queue, for the next Kit process to resume in
// the same sandbox.

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// handOffToolWait is how long shutdown lets a workspace tool call that is
// already running finish before it stops the run. A command still going
// after that is cancelled, and the resumed run is told so.
var handOffToolWait = 5 * time.Second

func logErr(what string, runID uuid.UUID, err error) {
	slog.Error(what, "run_id", runID, "error", err)
}

// Shutdown saves and hands off every run of this process that has a
// sandbox open, and waits for them until ctx ends. After it, no run of
// this process opens a sandbox. Kit's shutdown path calls it and waits.
// It returns how many runs were handed off.
func Shutdown(ctx context.Context) int {
	if instance == nil || instance.svc == nil {
		return 0
	}
	return instance.svc.work.shutdown(ctx)
}

func (ws *workspaces) shutdown(ctx context.Context) int {
	ws.mu.Lock()
	ws.draining = true
	live := make([]*workspace, 0, len(ws.byRun))
	for _, w := range ws.byRun {
		live = append(live, w)
	}
	ws.mu.Unlock()

	var wg sync.WaitGroup
	var mu sync.Mutex
	n := 0
	for _, w := range live {
		wg.Go(func() {
			if ws.handOff(ctx, w) {
				mu.Lock()
				n++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return n
}

// handOff stops one run's stretch and waits for it to save and let go.
// A run with no sandbox open has nothing to save and is left alone. It
// reports whether the run was handed off.
func (ws *workspaces) handOff(ctx context.Context, w *workspace) bool {
	// Let a tool call that is mid-flight finish, briefly: its result
	// then reaches the session before the run stops.
	locked := make(chan struct{})
	go func() {
		w.mu.Lock()
		close(locked)
	}()
	wait := time.NewTimer(handOffToolWait)
	defer wait.Stop()
	held := false
	select {
	case <-locked:
		held = true
	case <-wait.C:
	case <-ctx.Done():
	}
	if held {
		open := w.sess != nil && !w.ended
		if open {
			w.handingOff = true
		}
		w.mu.Unlock()
		if !open {
			return false
		}
	} else {
		// The call is still going. Mark the hand-off without the lock;
		// finish reads it under the lock once the call returns.
		go func() { <-locked; w.mu.Unlock() }()
		w.handOffAsked.Store(true)
	}
	w.stop()
	select {
	case <-w.done:
		return w.handedOff.Load()
	case <-ctx.Done():
		slog.Error("shutdown: a run did not save its sandbox in time", "run_id", w.run.ID, "tenant_id", w.run.TenantID)
		return false
	}
}

// letGo is finish for a stretch stopped by shutdown: keep/ is saved, the
// versions it now matches are recorded, and the sandbox is detached, not
// destroyed. The caller holds w.mu. It reports false when the sandbox
// cannot be left for a later process, and the caller closes it as usual.
func (ws *workspaces) letGo(ctx context.Context, w *workspace) bool {
	det, ok := w.sess.(SandboxDetacher)
	if !ok {
		return false
	}
	if run, err := getRun(ctx, ws.pool, w.run.TenantID, w.run.ID); err != nil || run == nil || !run.IsLive() {
		return false // the run ended on its own; there is nothing to resume
	}
	rep := ws.syncBack(ctx, w)
	ws.report(ctx, w, rep)
	if err := ws.saveRecord(ctx, w, true); err != nil {
		logErr("shutdown: recording workspace", w.run.ID, err)
		return false
	}
	if err := det.Detach(ctx); err != nil {
		logErr("shutdown: detaching sandbox", w.run.ID, err)
	}
	ws.addSandboxTime(ctx, w)
	w.sess, w.layout, w.base = nil, nil, nil
	w.handedOff.Store(true)
	ws.mu.Lock()
	ws.handedOff[w.run.ID] = true
	ws.mu.Unlock()
	slog.Info("shutdown: run saved and handed off", "run_id", w.run.ID, "tenant_id", w.run.TenantID, "saved", len(rep.saved))
	return true
}

// tookHandOff reports, once, whether the stretch that just ended was
// handed off by shutdown rather than finished.
func (ws *workspaces) tookHandOff(runID uuid.UUID) bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	was := ws.handedOff[runID]
	delete(ws.handedOff, runID)
	return was
}

// handBack ends a stretch that shutdown handed off: what it spent is
// recorded, the run stays 'running', and its job goes back to the queue
// under this stretch's own claim, for the next Kit process to pick up.
func (a *AgentsApp) handBack(ctx context.Context, rc *runCtx, used usageDelta) error {
	rc.parked = true // not over: nothing to report on the task
	sctx, cancel := detached(ctx)
	defer cancel()
	if err := addRunUsage(sctx, a.pool, rc.tenant.ID, rc.run.ID, used); err != nil {
		logErr("recording agent run usage", rc.run.ID, err)
	}
	return models.UnclaimJob(sctx, a.pool, rc.tenant.ID, rc.job.ID, rc.job.ClaimToken, rc.job.ResumeSessionID)
}
