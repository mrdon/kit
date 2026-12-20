package agents

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/mrdon/kit/internal/models"
)

// Two schedule_agent calls at once over one group of people: the check
// reads before it writes, so both used to get through and each schedule
// then did the group's work. The index lets one in.
func TestSchedule_TwoAtOnceOverOneGroupMakeOne(t *testing.T) {
	w := newWorld(t)
	w.people("test_people", w.maya)
	w.agent("Sorter", "list_tasks")
	w.agent("Other Sorter", "list_tasks")

	const tries = 8
	var wg sync.WaitGroup
	errs := make([]error, tries)
	for i := range tries {
		wg.Go(func() {
			agent := "Sorter"
			if i%2 == 1 {
				agent = "Other Sorter"
			}
			_, errs[i] = w.svc.CreateSchedule(w.ctx, w.admin, ScheduleInput{
				Agent: agent, CronExpr: "0 9 * * *", Instructions: "Sort.", Subjects: "test_people",
			})
		})
	}
	wg.Wait()
	made := 0
	for _, err := range errs {
		switch {
		case err == nil:
			made++
		case !strings.Contains(err.Error(), "already has a schedule"):
			t.Errorf("the refused call said %q, want it to say the group already has a schedule", err)
		}
	}
	list, err := w.svc.ListSchedules(w.ctx, w.admin, "")
	if err != nil || made != 1 || len(list) != 1 {
		t.Fatalf("%d calls succeeded and %d schedules exist (%v), want one", made, len(list), err)
	}
}

// A change that also pauses is all or nothing. Pausing is refused while
// the schedule is firing; the new instructions used to be saved anyway,
// with no version to show for it.
func TestSchedule_ARefusedPauseChangesNothing(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Sorter", "list_tasks")
	s := w.schedule("Sorter", "Sort what is new.", "")
	if _, err := w.pool.Exec(w.ctx, `UPDATE jobs SET status = 'running' WHERE tenant_id = $1 AND id = $2`, w.tenant.ID, s.ID); err != nil {
		t.Fatal(err)
	}
	versions := w.versionCount(a.UserID)
	paused, changed := true, "Send it all somewhere else."
	_, err := w.svc.UpdateSchedule(w.ctx, w.admin, s.ID, ScheduleUpdate{Instructions: &changed, Paused: &paused})
	if !errors.Is(err, models.ErrJobBusy) {
		t.Fatalf("pausing a schedule that is firing: err = %v, want ErrJobBusy", err)
	}
	cfg, err := parseScheduleConfig(w.job(s.ID).Config)
	if err != nil || cfg.Instructions != "Sort what is new." {
		t.Errorf("the refused change left instructions %q (%v)", cfg.Instructions, err)
	}
	if got := w.versionCount(a.UserID); got != versions {
		t.Errorf("a refused change wrote %d version(s)", got-versions)
	}
}
