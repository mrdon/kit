package agents

// The Settled path: when a run on a task a trigger binding opened ends,
// however it ended, the binding's kind is told. endRun is the one place
// every end goes through (finished, failed, stopped at the limit, cut
// off, recovered, skipped); a run that was refused before it was queued
// never reaches it, so Enqueue calls in directly.

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/task"
)

// onRunEnded is set by the agents app's Init; nil until then.
var onRunEnded func(ctx context.Context, tenantID, runID uuid.UUID, status string)

type infraKey struct{}

// markInfra says the run that ends under ctx never had a fair try (the
// model API failed, Kit shut down), so the kind does not count it
// against the work.
func markInfra(ctx context.Context) context.Context {
	return context.WithValue(ctx, infraKey{}, true)
}

func isInfra(ctx context.Context) bool {
	v, _ := ctx.Value(infraKey{}).(bool)
	return v
}

// settleRun tells the kind of the binding that opened a run's task how
// the run ended. It never fails the end of the run: problems are logged.
// The task is read as it is at this moment, which for a run that just
// finished may be before its outcome (close, block) is applied to it.
func (s *AgentService) settleRun(ctx context.Context, tenantID, runID uuid.UUID, status string) {
	if q := settleQueueFrom(ctx); q != nil {
		q.add(func(c context.Context) { s.settleRun(c, tenantID, runID, status) }, ctx)
		return
	}
	infra := isInfra(ctx)
	ctx, cancel := detached(ctx)
	defer cancel()
	run, err := getRun(ctx, s.pool, tenantID, runID)
	if err != nil || run == nil || run.TaskID == nil {
		if err != nil {
			slog.Error("settling run: loading it", "run_id", runID, "error", err)
		}
		return
	}
	t, err := task.Service().GetUnscoped(ctx, tenantID, *run.TaskID)
	if err != nil || t == nil || t.TriggerBindingID == nil {
		if err != nil {
			slog.Error("settling run: loading its task", "run_id", runID, "error", err)
		}
		return
	}
	b, err := getBinding(ctx, s.pool, tenantID, *t.TriggerBindingID)
	if err != nil || b == nil {
		if err != nil {
			slog.Error("settling run: loading its binding", "run_id", runID, "error", err)
		}
		return // the binding was deleted
	}
	if status == StatusFailed {
		s.alertIfFailing(ctx, run, b)
	}
	kind, ok := agenthooks.TriggerKindByName(b.Kind)
	if !ok || kind.Settled == nil {
		return
	}
	kind.Settled(ctx, b.hook(), agenthooks.TaskRef{ID: t.ID, Title: t.Title, Subject: t.OnBehalfOf},
		runOutcome(status, infra))
}

// settleQueue holds the settles that arise while a kind is inside Poll,
// to run once it returns.
type settleQueue struct {
	mu    sync.Mutex
	calls []func(context.Context)
	ctxs  []context.Context
}

type queueKey struct{}

func withSettleQueue(ctx context.Context, q *settleQueue) context.Context {
	return context.WithValue(ctx, queueKey{}, q)
}

func settleQueueFrom(ctx context.Context) *settleQueue {
	q, _ := ctx.Value(queueKey{}).(*settleQueue)
	return q
}

func (q *settleQueue) add(f func(context.Context), at context.Context) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls, q.ctxs = append(q.calls, f), append(q.ctxs, at)
}

// flush runs the queued settles, each with the context it was raised
// under (so its infra mark is kept) minus the queue.
func (q *settleQueue) flush(_ context.Context) {
	q.mu.Lock()
	calls, ctxs := q.calls, q.ctxs
	q.calls, q.ctxs = nil, nil
	q.mu.Unlock()
	for i, f := range calls {
		f(withSettleQueue(ctxs[i], nil))
	}
}

// preparePayload builds what a run on a trigger's task starts from, for a
// fresh run only: a resumed or recovered run already has it in its
// session. stop is true when the run was ended here because the kind
// found nothing for it to do (the person opted out since, the batch is
// gone); that run is completed, not failed, and Settled hears of it.
func (a *AgentsApp) preparePayload(ctx context.Context, rc *runCtx) (stop bool, err error) {
	t := rc.task
	if t == nil || t.TriggerBindingID == nil || rc.resumed || rc.recovery != nil || rc.run.Status == StatusWaitingDecision {
		return false, nil
	}
	b, err := getBinding(ctx, a.pool, rc.tenant.ID, *t.TriggerBindingID)
	if err != nil {
		return false, err
	}
	if b == nil {
		return false, nil // the binding was deleted; the task carries on without its payload
	}
	kind, ok := agenthooks.TriggerKindByName(b.Kind)
	if !ok || kind.Payload == nil {
		return false, nil
	}
	text, err := kind.Payload(ctx, b.hook(), agenthooks.TaskRef{ID: t.ID, Title: t.Title, Subject: t.OnBehalfOf})
	var skip *agenthooks.SkipRun
	switch {
	case errors.As(err, &skip):
		_, err := endRun(ctx, a.pool, rc.tenant.ID, rc.run.ID, StatusCompleted, skip.Why, "")
		return true, err
	case err != nil:
		return true, a.failRun(ctx, rc, "could not gather what to work on: "+err.Error())
	}
	rc.payload = text
	return false, nil
}
