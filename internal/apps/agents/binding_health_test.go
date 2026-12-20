package agents

import (
	"strings"
	"testing"
)

// A trigger binding whose tasks keep ending in failed runs is reported to
// the admins once, on the third failure in a row, not on every run after.
func TestBindingHealth_ThreeFailuresInARowTellTheAdminsOnce(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Sorter", "list_tasks")
	b := w.bindSchedule(a.Name, salesTax)
	told := func() int {
		n := 0
		for _, c := range w.briefings() {
			if strings.Contains(c.Title, "Sorter keeps failing") {
				n++
			}
		}
		return n
	}
	for i := 1; i <= 4; i++ {
		tk := w.assign("Sort the pile", a.UserID)
		if _, err := w.pool.Exec(w.ctx, `UPDATE app_tasks SET trigger_binding_id = $3 WHERE tenant_id = $1 AND id = $2`,
			w.tenant.ID, tk.ID, b.ID); err != nil {
			t.Fatal(err)
		}
		w.llm.script(say("I could not make sense of it."))
		w.runDue()
		failed := 0
		for _, r := range w.runs() {
			if r.Status == StatusFailed {
				failed++
			}
		}
		if failed != i {
			t.Fatalf("after %d runs, %d failed (%+v)", i, failed, w.runs())
		}
		want := 0
		if i >= failuresBeforeAlert {
			want = 1
		}
		if got := told(); got != want {
			t.Errorf("after %d failures admins were told %d times, want %d", i, got, want)
		}
	}
}
