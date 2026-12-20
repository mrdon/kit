package agents

import (
	"context"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
	"github.com/mrdon/kit/internal/apps/task"
)

// A later run on a batch task (someone comments on it) is not about the
// mail any more: it works from the task and its comments, and the task is
// not cancelled out from under it.
func TestMailTrigger_ALaterRunOnABatchTaskIsNotCancelled(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	box.Deliver(emailtest.Mail{From: "dana@acme.test", Subject: "ASKMAIL one", Text: "x"})
	m.routeScripts(scriptFor{"ASKMAIL", []anthropic.Response{
		callTool(toolFinishTaskRun, map[string]any{"summary": "Need your call on the keg order.", "outcome": OutcomeBlocked}),
	}})
	m.pollMail()
	tk := m.mailTasks(b)[0]
	if got, _ := m.taskNow(tk.ID); got.Status != "blocked" {
		t.Fatalf("setup: task = %s, want blocked waiting on the person", got.Status)
	}
	if err := task.Service().AddComment(m.ctx, m.maya, tk.ID, "Go ahead and order it."); err != nil {
		t.Fatal(err)
	}
	m.llm.script(finishOnly("Ordered."))
	m.drain()
	runs := m.runs()
	if len(runs) != 2 || runs[1].Status != StatusCompleted || strings.Contains(runs[1].Summary, "dealt with") {
		t.Fatalf("runs = %+v, want the second to run, not be skipped", runs)
	}
	if got, _ := m.taskNow(tk.ID); got.Status == "cancelled" {
		t.Error("the later run's task was cancelled")
	}
	// A blocked task waiting on the person survives the next batch.
	box.Deliver(emailtest.Mail{From: "sam@farm.test", Subject: "NEXTMAIL two", Text: "x"})
	m.routeScripts(scriptFor{"NEXTMAIL", []anthropic.Response{finishOnly("read")}})
	m.pollMail()
	if got, _ := m.taskNow(tk.ID); got.Status == "cancelled" {
		t.Error("a task whose run completed was cancelled by the next batch")
	}
}

// Opting out while a batch waits clears it at the next poll and cancels its
// task; the cursor stays, so opting back in reads the mail.
func TestMailTrigger_OptingOutClearsAWaitingBatchAtThePoll(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	box.Deliver(emailtest.Mail{From: "dana@acme.test", Subject: "WAITMAIL", Text: "x"})
	if err := m.poll(task.TriggerEmailNewMail); err != nil { // queued, not run
		t.Fatal(err)
	}
	m.optIn(m.maya, b, false)
	if err := m.poll(task.TriggerEmailNewMail); err != nil {
		t.Fatal(err)
	}
	if st := m.boxState(b, m.maya); st.Pending != nil || st.LastUID != 0 {
		t.Fatalf("place after opting out = %+v, want nothing in flight and the cursor where it was", st)
	}
	if tk := m.mailTasks(b); len(tk) != 1 || tk[0].Status != "cancelled" {
		t.Errorf("the waiting batch's task = %+v, want cancelled", tk)
	}
	m.optIn(m.maya, b, true)
	m.routeScripts(scriptFor{"WAITMAIL", []anthropic.Response{finishOnly("read")}})
	m.pollMail()
	if len(m.callsMentioning("WAITMAIL")) != 1 || m.boxState(b, m.maya).LastUID != 1 {
		t.Errorf("the mail was not read once they opted back in: %+v", m.boxState(b, m.maya))
	}
}

// Repointing a binding with a batch waiting does not stall: the old
// agent's task is dropped, uncounted, and the new agent reads the mail.
func TestMailTrigger_RepointingABindingWithABatchWaitingLosesNothing(t *testing.T) {
	m := newTriggerMail(t)
	m.agent("New Triage", mailTools...)
	box := m.connect(m.maya, "maya@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	box.Deliver(emailtest.Mail{From: "dana@acme.test", Subject: "REPOINTMAIL", Text: "x"})
	if err := m.poll(task.TriggerEmailNewMail); err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.UpdateBinding(m.ctx, m.admin, b.ID, BindingInput{Agent: ptr("New Triage")}); err != nil {
		t.Fatal(err)
	}
	m.optIn(m.maya, b, true) // repointing clears opt-ins
	m.routeScripts(scriptFor{"REPOINTMAIL", []anthropic.Response{finishOnly("read")}})
	m.pollMail()
	m.pollMail()
	if len(m.callsMentioning("REPOINTMAIL")) != 1 || m.boxState(b, m.maya).LastUID != 1 {
		t.Fatalf("the mail was shown %d times, place %+v", len(m.callsMentioning("REPOINTMAIL")), m.boxState(b, m.maya))
	}
	tasks := m.mailTasks(b)
	if len(tasks) != 2 || tasks[0].Status != "cancelled" {
		t.Errorf("tasks = %+v, want the old agent's cancelled and a new one", tasks)
	}
}

// A run that fails after the batch was built but before the model was
// called (a bad model setting) never read the mail: no strike.
func TestMailTrigger_AFailureBeforeTheModelIsCalledCountsNothing(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	deliverN(box, 2)
	if _, err := m.pool.Exec(m.ctx, `UPDATE agent_profiles SET default_model = 'openai:gpt' WHERE tenant_id = $1`, m.tenant.ID); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		m.pollMail()
	}
	if st := m.boxState(b, m.maya); st.Failures != 0 || st.Size != nil || st.LastUID != 0 || st.Pending == nil {
		t.Fatalf("after three runs that failed before the model: %+v, want nothing counted and the batch in flight", st)
	}
}

// Deleting a binding drops what was kept for it.
func TestMailTrigger_DeletingABindingDropsItsMailRows(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	deliverN(box, 1)
	m.behave()
	m.pollMail()
	if err := m.svc.DeleteBinding(m.ctx, m.admin, b.ID); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"app_task_triage_mailboxes", "app_task_triage_mail"} {
		var n int
		if err := m.pool.QueryRow(m.ctx, `SELECT count(*) FROM `+table+` WHERE tenant_id = $1 AND binding_id = $2`, m.tenant.ID, b.ID).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s still has %d rows for the deleted binding (%v)", table, n, err)
		}
	}
}

// A run parked on a card and resumed is not handed the payload again.
func TestPayload_NotBuiltAgainWhenAParkedRunResumes(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	calls := 0
	f := registerFake(t, func(k *agenthooks.TriggerKind) {
		k.Personal, k.SetsSubject = true, true
		k.Payload = func(context.Context, agenthooks.Binding, agenthooks.TaskRef) (string, error) {
			calls++
			return "THE PAYLOAD", nil
		}
	})
	b := w.bind(f.name, a.Name)
	if _, err := w.svc.SetOptin(w.ctx, w.maya, b.ID, true); err != nil {
		t.Fatal(err)
	}
	f.onPoll = func(ctx context.Context, in agenthooks.PollInput) error {
		p := w.maya.UserID
		_, err := in.Open(ctx, agenthooks.TaskSpec{Title: "Mail", DedupKey: "m", Subject: &p})
		return err
	}
	if err := w.poll(f.name); err != nil {
		t.Fatal(err)
	}
	run := w.onlyRun()
	tk, _ := w.taskNow(*run.TaskID)
	for _, status := range []string{StatusQueued, StatusWaitingDecision} {
		before := calls
		rc := &runCtx{task: tk, tenant: w.tenant, run: &Run{ID: run.ID, Status: status, TaskID: run.TaskID}}
		if _, err := instance.preparePayload(w.ctx, rc); err != nil {
			t.Fatal(err)
		}
		if got := calls - before; (status == StatusQueued) != (got == 1) || (status == StatusWaitingDecision && rc.payload != "") {
			t.Errorf("run in status %s: payload built %d times, payload %q", status, got, rc.payload)
		}
	}
}
