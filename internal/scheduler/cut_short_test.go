package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// A job whose context is cancelled under it (the claim looked lost, or
// the process is stopping) has not finished. Its completion used to be
// written anyway, on the detached context: the row went back to rest with
// "context canceled" as its outcome and the work was never done. It is
// now left 'running' under its claim for the recovery sweep to hand back.
func TestJobCutShort_IsLeftForRecoveryNotRecordedAsDone(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterJobRunner(&builtinRunner{s: f.sched})
	t.Cleanup(func() { ClearJobRunnerForTest(string(models.JobTypeBuiltin)) })

	var started atomic.Int64
	RegisterScheduledTask(ScheduledTask{
		Key: "test.cutshort", Description: "is interrupted", DefaultCron: "*/5 * * * *", LLMBound: true,
		Run: func(ctx context.Context, _ models.Job) error {
			started.Add(1)
			<-ctx.Done()
			return ctx.Err()
		},
	})
	f.reconcile(t)
	f.backdate(t, 1)
	due := f.row(t, "test.cutshort").NextRunAt
	ctx, cancel := context.WithCancel(f.ctx)
	lane := agentLane(f.sched, 1)
	lane.claimAndDispatch(ctx, []uuid.UUID{f.tenant.ID})
	waitFor(t, func() bool { return started.Load() == 1 }, "start")
	cancel()
	lane.drain()

	row := f.row(t, "test.cutshort")
	if row.Status != models.JobStatusRunning || row.ClaimToken == nil {
		t.Fatalf("after the cut: status %q token %v, want still running under its claim", row.Status, row.ClaimToken)
	}
	if row.LastError != nil || !row.NextRunAt.Equal(due) {
		t.Errorf("after the cut: last_error %v next_run_at %v (was %v), want no outcome recorded", row.LastError, row.NextRunAt, due)
	}
	// The sweep hands it back, and it runs again.
	if _, err := f.pool.Exec(f.ctx, `UPDATE jobs SET claimed_at = now() - interval '1 hour' WHERE tenant_id = $1 AND id = $2`,
		f.tenant.ID, row.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := models.RecoverStuckTasksForTenants(f.ctx, f.pool, []uuid.UUID{f.tenant.ID}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if back := f.row(t, "test.cutshort"); back.Status != models.JobStatusActive {
		t.Errorf("after recovery: status %q, want active", back.Status)
	}
}
