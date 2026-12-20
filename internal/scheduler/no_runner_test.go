package scheduler

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// A claimed row whose job_type has no runner is deferred an hour with the
// reason: still active (a rolling deploy's old binary must not switch off
// a job type only the new one knows), but not claimed again on every tick.
func TestDispatch_DefersARowWithNoRunner(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterScheduledTask(ScheduledTask{Key: "test.ghost", Description: "x", DefaultCron: "*/5 * * * *", Run: noopRun})
	f.reconcile(t)
	f.backdate(t, 1)
	row := f.row(t, "test.ghost")
	if _, err := f.pool.Exec(f.ctx, `UPDATE jobs SET job_type = 'no_such_type' WHERE tenant_id = $1 AND id = $2`, f.tenant.ID, row.ID); err != nil {
		t.Fatal(err)
	}
	jobs, err := models.ClaimDueTasksForTenants(f.ctx, f.pool, []uuid.UUID{f.tenant.ID}, models.JobLane(row.Lane), 1, 0)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim = %d jobs, err %v", len(jobs), err)
	}
	f.sched.dispatchTask(f.ctx, &jobs[0])

	got := f.row(t, "test.ghost")
	if got.Status != models.JobStatusActive || got.LastError == nil || *got.LastError != "no runner for job type no_such_type" {
		t.Fatalf("row = %s / %v, want active with the reason", got.Status, got.LastError)
	}
	if time.Until(got.NextRunAt) < 50*time.Minute {
		t.Fatalf("next_run_at = %v, want about an hour out", got.NextRunAt)
	}
	again, _ := models.ClaimDueTasksForTenants(f.ctx, f.pool, []uuid.UUID{f.tenant.ID}, models.JobLane(row.Lane), 1, 0)
	if len(again) != 0 {
		t.Errorf("the deferred row was claimed again: %d", len(again))
	}
}
