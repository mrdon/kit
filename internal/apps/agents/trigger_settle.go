package agents

// The Settled path: when a run on a task a trigger binding opened ends,
// however it ended, the binding's kind is told. endRun is the one place
// every end goes through (finished, failed, stopped at the limit, cut
// off, recovered, skipped); a run that was refused before it was queued
// never reaches it, so Enqueue calls in directly.

import (
	"context"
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
	kind, ok := agenthooks.TriggerKindByName(b.Kind)
	if !ok || kind.Settled == nil {
		return
	}
	kind.Settled(ctx, b.hook(), agenthooks.TaskRef{ID: t.ID, Title: t.Title, Subject: t.OnBehalfOf},
		cronOutcome(status, infra))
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
