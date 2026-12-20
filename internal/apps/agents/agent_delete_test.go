package agents

import (
	"testing"

	"github.com/mrdon/kit/internal/apps/task"
)

// Deleting an agent removes its bindings, and each kind's Deleted hook
// then drops what it kept for them: for email triage, the open batch
// tasks, the batches in flight and the per-mailbox rows.
func TestAgentDelete_CleansUpTheMailTriageItHeld(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail() // places the mailbox
	deliverN(box, 2)
	if err := m.poll(task.TriggerEmailNewMail); err != nil { // opens the batch task; its run is not started
		t.Fatalf("polling: %v", err)
	}
	open := m.mailTasks(b)
	if len(open) != 1 || task.IsClosed(open[0].Status) {
		t.Fatalf("setup: batch tasks = %+v, want one open", open)
	}
	if st := m.boxState(b, m.maya); !st.Found || st.Pending == nil {
		t.Fatalf("setup: the mailbox row should hold a batch in flight: %+v", st)
	}

	if _, err := m.svc.Delete(m.ctx, m.admin, mailAgentName); err != nil {
		t.Fatalf("deleting the agent: %v", err)
	}

	if bs, _ := m.svc.ListBindings(m.ctx, m.admin, "", ""); len(bs) != 0 {
		t.Errorf("the deleted agent's bindings remain: %+v", bs)
	}
	var status string
	if err := m.pool.QueryRow(m.ctx, `SELECT status FROM app_tasks WHERE tenant_id = $1 AND id = $2`,
		m.tenant.ID, open[0].ID).Scan(&status); err != nil || !task.IsClosed(status) {
		t.Errorf("the open batch task is %q (%v), want it cancelled", status, err)
	}
	for _, table := range []string{"app_task_triage_mailboxes", "app_task_triage_mail"} {
		var n int
		if err := m.pool.QueryRow(m.ctx, `SELECT count(*) FROM `+table+` WHERE tenant_id = $1 AND binding_id = $2`,
			m.tenant.ID, b.ID).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s still has %d rows for the deleted agent's binding (%v)", table, n, err)
		}
	}
}
