package agents

// Review findings on the mail trigger: where seeding starts, the old
// intake row used once, and how a batch's task is closed.

import (
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/services"
)

func (m *mailWorld) oldIntakeRow(enabled bool, mark time.Time) {
	m.t.Helper()
	if _, err := m.pool.Exec(m.ctx, `
		INSERT INTO app_task_email_intake (tenant_id, user_id, enabled, last_scanned_at, extra_instructions) VALUES ($1, $2, $3, $4, 'Skip the guild.')`,
		m.tenant.ID, m.maya.UserID, enabled, mark); err != nil {
		m.t.Fatal(err)
	}
}

func (m *mailWorld) oldIntakeEnabled() bool {
	m.t.Helper()
	var on bool
	if err := m.pool.QueryRow(m.ctx, `SELECT enabled FROM app_task_email_intake WHERE tenant_id = $1 AND user_id = $2`,
		m.tenant.ID, m.maya.UserID).Scan(&on); err != nil {
		m.t.Fatal(err)
	}
	return on
}

// The cut is exact on the message dates whatever day the server thinks it
// is: mail a minute after the mark is read, a minute before is not.
func TestMailTrigger_SeedingCutsExactlyAtTheWatermark(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	mark := time.Now().Add(-5 * time.Hour).Truncate(time.Second)
	m.oldIntakeRow(true, mark)
	box.Deliver(emailtest.Mail{From: "a@x.test", Subject: "JUSTBEFORE", Date: mark.Add(-time.Minute), Text: "x"})
	box.Deliver(emailtest.Mail{From: "a@x.test", Subject: "JUSTAFTER", Date: mark.Add(time.Minute), Text: "x"})
	m.optIn(m.maya, m.bindMail(mailAgentName), true)
	m.routeScripts(scriptFor{"JUSTAFTER", []anthropic.Response{finishOnly("1 read")}})
	m.pollMail()
	if len(m.callsMentioning("JUSTAFTER")) != 1 || len(m.callsMentioning("JUSTBEFORE")) != 0 {
		t.Errorf("after: %d call(s), before: %d call(s); want 1 and 0", len(m.callsMentioning("JUSTAFTER")), len(m.callsMentioning("JUSTBEFORE")))
	}
}

// The old row is used once. A binding deleted and made again starts at the
// end of the mailbox; it does not replay from the frozen watermark.
func TestMailTrigger_TheOldRowIsUsedOnce(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	mark := time.Now().Add(-5 * time.Hour).Truncate(time.Second)
	m.oldIntakeRow(true, mark)
	box.Deliver(emailtest.Mail{From: "a@x.test", Subject: "FIRSTMAIL", Date: mark.Add(time.Minute), Text: "x"})
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.routeScripts(scriptFor{"FIRSTMAIL", []anthropic.Response{finishOnly("1 read")}})
	m.pollMail()
	if m.oldIntakeEnabled() {
		t.Error("the old row is still enabled after it started a cursor")
	}
	if err := m.svc.DeleteBinding(m.ctx, m.admin, b.ID); err != nil {
		t.Fatal(err)
	}
	b2 := m.bindMail(mailAgentName)
	m.optIn(m.maya, b2, true)
	calls := len(m.llm.calls())
	m.pollMail()
	if n := len(m.llm.calls()) - calls; n != 0 {
		t.Errorf("a binding made again replayed mail: %d model calls", n)
	}
}

// A row that is switched off, or whose watermark is older than a week, is
// never a place to start from.
func TestMailTrigger_ADisabledOrStaleOldRowStartsAtTheEnd(t *testing.T) {
	for name, tc := range map[string]struct {
		enabled bool
		age     time.Duration
	}{"disabled": {false, 5 * time.Hour}, "stale": {true, 10 * 24 * time.Hour}} {
		t.Run(name, func(t *testing.T) {
			m := newTriggerMail(t)
			box := m.connect(m.maya, "maya@gravity.test")
			m.oldIntakeRow(tc.enabled, time.Now().Add(-tc.age))
			box.Deliver(emailtest.Mail{From: "a@x.test", Subject: "HISTORY", Date: time.Now().Add(-time.Hour), Text: "x"})
			m.optIn(m.maya, m.bindMail(mailAgentName), true)
			m.pollMail()
			if len(m.callsMentioning("HISTORY")) != 0 {
				t.Errorf("history was replayed from a %s row", name)
			}
			if m.oldIntakeEnabled() {
				t.Errorf("a %s row was left enabled", name)
			}
			if n, _ := m.instructionsFor(mailAgentName, m.maya.UserID); name == "disabled" && n != 0 {
				t.Errorf("a disabled row's note was copied")
			}
		})
	}
}

// A batch task the person took for herself is not the binding being
// repointed: it is not cancelled.
func TestMailTrigger_ATaskThePersonTookIsNotARepoint(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	deliverN(box, 1)
	if err := m.poll(task.TriggerEmailNewMail); err != nil { // queued, not run
		t.Fatal(err)
	}
	tk := m.mailTasks(b)
	if len(tk) != 1 {
		t.Fatalf("tasks = %+v", tk)
	}
	if _, err := task.Service().Update(m.ctx, m.maya, tk[0].ID, task.UpdateInput{NewAssigneeUserID: &m.maya.UserID}); err != nil {
		t.Fatal(err)
	}
	if err := m.poll(task.TriggerEmailNewMail); err != nil {
		t.Fatal(err)
	}
	if got := m.mailTasks(b); len(got) != 1 || strings.Contains(got[0].Status, "cancel") {
		t.Errorf("the task she took was treated as a repoint: %+v", got)
	}
}

// Deleting a binding cancels its open batch tasks.
func TestMailTrigger_DeletingABindingCancelsItsBatchTasks(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	deliverN(box, 1)
	if err := m.poll(task.TriggerEmailNewMail); err != nil {
		t.Fatal(err)
	}
	if err := m.svc.DeleteBinding(m.ctx, m.admin, b.ID); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := m.pool.QueryRow(m.ctx, `SELECT count(*) FROM app_tasks WHERE tenant_id = $1 AND trigger_binding_id = $2 AND status NOT IN ('done', 'cancelled')`,
		m.tenant.ID, b.ID).Scan(&open); err != nil || open != 0 {
		t.Errorf("%d batch task(s) still open after the binding was deleted (%v)", open, err)
	}
}

// An opted-out person's waiting batch is cleared without moving the cursor
// even when its mail was already shown to a run.
func TestMailTrigger_OptOutAfterTheBatchWasShownLeavesTheCursor(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	deliverN(box, 2)
	if err := m.poll(task.TriggerEmailNewMail); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pool.Exec(m.ctx, `UPDATE app_task_triage_mailboxes SET pending_shown = true WHERE tenant_id = $1 AND binding_id = $2`, m.tenant.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	m.optIn(m.maya, b, false)
	if err := m.poll(task.TriggerEmailNewMail); err != nil {
		t.Fatal(err)
	}
	if st := m.boxState(b, m.maya); st.Pending != nil || st.LastUID != 0 || st.Failures != 0 {
		t.Errorf("place = %+v, want the batch cleared and nothing moved or counted", st)
	}
}

// A memory of another kind that already has the note's name is left alone:
// the copy is skipped, not written over it.
func TestMailTrigger_TheNoteDoesNotOverwriteAnotherKindOfMemory(t *testing.T) {
	m := newTriggerMail(t)
	m.connect(m.maya, "maya@gravity.test")
	m.oldIntakeRow(true, time.Now().Add(-time.Hour))
	if _, err := services.NewMemoryService(m.pool).SaveMemory(m.ctx, m.maya, services.MemorySave{
		Scope: "agent_user", Agent: mailAgentName, Name: "email-intake-notes", Content: "a plain fact",
	}); err != nil {
		t.Fatal(err)
	}
	m.optIn(m.maya, m.bindMail(mailAgentName), true)
	m.pollMail()
	var content string
	if err := m.pool.QueryRow(m.ctx, `SELECT content FROM memories WHERE tenant_id = $1 AND name = 'email-intake-notes'`, m.tenant.ID).Scan(&content); err != nil || content != "a plain fact" {
		t.Errorf("the memory is now %q (%v), want it untouched", content, err)
	}
}
