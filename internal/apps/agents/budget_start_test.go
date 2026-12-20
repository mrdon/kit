package agents

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The budget is looked at again when a run starts. One poll can queue a
// run per person while there is still budget; the first of them can spend
// the rest, and the others used to run anyway. Admins are told once for
// the binding, not once per task.
func TestBudget_IsCheckedAgainWhenARunStarts(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Sorter", "list_tasks")
	b := w.bindSchedule(a.Name, salesTax)
	tasks := []uuid.UUID{
		w.subjectTask("Sort Maya's", a.UserID, w.maya).ID,
		w.subjectTask("Sort Omar's", a.UserID, w.omar).ID,
	}
	for _, id := range tasks {
		if _, err := w.pool.Exec(w.ctx, `UPDATE app_tasks SET trigger_binding_id = $3 WHERE tenant_id = $1 AND id = $2`,
			w.tenant.ID, id, b.ID); err != nil {
			t.Fatal(err)
		}
	}
	runs := w.runs()
	if len(runs) != 2 || runs[0].Status != StatusQueued || runs[1].Status != StatusQueued {
		t.Fatalf("setup: runs = %+v, want two queued", runs)
	}
	// As if the first run had spent the day's budget.
	if _, err := w.pool.Exec(w.ctx, `UPDATE agent_runs SET cost_usd = $3 WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, runs[0].ID, a.DailyBudgetUSD+1); err != nil {
		t.Fatal(err)
	}
	before := len(w.llm.calls())
	for range 4 {
		w.runDue()
	}
	if n := len(w.llm.calls()) - before; n != 0 {
		t.Fatalf("with the budget spent, %d model call(s) were made", n)
	}
	for _, r := range w.runs() {
		if r.Status != StatusSkippedBudget || !strings.Contains(r.Summary, "daily budget") {
			t.Errorf("run %s ended %s %q, want skipped_budget saying why", r.ID, r.Status, r.Summary)
		}
	}
	told := 0
	for _, c := range w.briefings() {
		if strings.Contains(c.Title, "spent its daily budget") {
			told++
		}
	}
	if told != 1 {
		t.Errorf("admins were told %d times, want once", told)
	}
}

// A task run is refused at its start the same way.
func TestBudget_ATaskRunQueuedBeforeTheBudgetRanOutDoesNotStart(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Copywriter", "list_tasks")
	w.assign("Write the poster copy", a.UserID)
	runs := w.runs()
	if len(runs) != 1 || runs[0].Status != StatusQueued {
		t.Fatalf("setup: runs = %+v, want one queued", runs)
	}
	zero := 0.0
	if _, err := w.svc.Update(w.ctx, w.admin, "Copywriter", UpdateInput{DailyBudgetUSD: &zero}); err != nil {
		t.Fatal(err)
	}
	w.runDue()
	if n := len(w.llm.calls()); n != 0 {
		t.Fatalf("with no budget, %d model call(s) were made", n)
	}
	if r := w.runs()[0]; r.Status != StatusSkippedBudget {
		t.Errorf("the run ended %s %q, want skipped_budget", r.Status, r.Summary)
	}
}
