package scheduler

import (
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// A claimed row whose job_type has no runner is retired with the reason,
// not handed back to be claimed again on every tick.
func TestDispatch_RetiresARowWithNoRunner(t *testing.T) {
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
	if got.Status != models.JobStatusInactive || got.LastError == nil || *got.LastError != "no runner for job type no_such_type" {
		t.Fatalf("row = %s / %v, want inactive with the reason", got.Status, got.LastError)
	}
	again, _ := models.ClaimDueTasksForTenants(f.ctx, f.pool, []uuid.UUID{f.tenant.ID}, models.JobLane(row.Lane), 1, 0)
	if len(again) != 0 {
		t.Errorf("the retired row was claimed again: %d", len(again))
	}
}
