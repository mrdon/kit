package agents

// Wakes that used to be lost, runs that used to be stranded, and what an
// admin taking something away does to work already in flight.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
)

// Review item 3a. A comment while a run is working used to wake nothing:
// the run never saw it and no later run was queued.
func TestWake_CommentWhileRunningQueuesAFollowUpRun(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	tk := w.assign("Write a post", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Posted for Thursday.", "outcome": OutcomeBlocked}))
	w.llm.onCall = func(n int) {
		if n == 1 { // the run is mid-turn; its prompt is already built
			if err := task.Service().AddComment(w.ctx, w.maya, tk.ID, "WAIT-IT-MOVED-TO-FRIDAY"); err != nil {
				t.Errorf("comment: %v", err)
			}
		}
	}
	w.runDue()
	w.llm.onCall = nil

	if strings.Contains(requestText(t, w.llm.calls()[0]), "WAIT-IT-MOVED-TO-FRIDAY") {
		t.Fatal("setup: the comment was meant to land after the run read the task")
	}
	runs := w.runs()
	if len(runs) != 2 || runs[0].Status != StatusCompleted {
		t.Fatalf("a comment during a run should queue a follow-up once it ends, got %+v", runs)
	}
	next := runs[1]
	if next.Status != StatusQueued || next.Trigger != TriggerComment || next.RequestedBy == nil || *next.RequestedBy != w.maya.UserID {
		t.Errorf("follow-up run = %+v, want queued, comment-triggered, requested by Maya", next)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Moved it to Friday.", "outcome": OutcomeDone}))
	w.runDue()
	calls := w.llm.calls()
	if !strings.Contains(requestText(t, calls[len(calls)-1]), "WAIT-IT-MOVED-TO-FRIDAY") {
		t.Error("the follow-up run should be shown the comment")
	}
	if n := len(w.runs()); n != 2 {
		t.Errorf("runs = %d, want 2: one follow-up, not one per later event", n)
	}
}

// A run that closes its task leaves nothing to follow up, and a comment
// made before a queued run starts needs no second run: it reads the log.
func TestWake_NoFollowUpWhenTheTaskClosedOrTheRunHadNotStarted(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	tk := w.assign("Write a post", a.UserID)
	// Before the run starts: it will read this itself.
	if err := task.Service().AddComment(w.ctx, w.maya, tk.ID, "Make it short."); err != nil {
		t.Fatalf("comment: %v", err)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Need the date.", "outcome": OutcomeBlocked}))
	w.runDue()
	if n := len(w.runs()); n != 1 {
		t.Fatalf("runs = %d, want 1: a comment made before the run started is in its prompt", n)
	}
	if !strings.Contains(requestText(t, w.llm.calls()[0]), "Make it short.") {
		t.Fatal("the run should have read the earlier comment")
	}

	// During a run that then finishes the task for good.
	if err := task.Service().AddComment(w.ctx, w.maya, tk.ID, "Thursday."); err != nil {
		t.Fatalf("comment: %v", err)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Posted.", "outcome": OutcomeDone}))
	w.llm.onCall = func(n int) {
		if n == 2 {
			if err := task.Service().AddComment(w.ctx, w.maya, tk.ID, "thanks"); err != nil {
				t.Errorf("comment: %v", err)
			}
		}
	}
	w.runDue()
	w.llm.onCall = nil
	if n := len(w.runs()); n != 2 {
		t.Errorf("runs = %d, want 2: a closed task gets no follow-up run", n)
	}
}

// Review item 3a, the waiting case. A comment while a run waits on an
// approval used to be invisible to the resumed run.
func TestWake_CommentWhileWaitingIsShownWhenTheRunResumes(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Poster", "post_to_channel")
	tk := w.assign("Announce trivia night", a.UserID)
	w.llm.script(callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Trivia Thursday"}))
	w.runDue()
	if w.onlyRun().Status != StatusWaitingDecision {
		t.Fatal("setup: the run should be waiting on its card")
	}
	if err := task.Service().AddComment(w.ctx, w.maya, tk.ID, "WAIT-IT-MOVED-TO-FRIDAY"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if got := w.onlyRun(); got.WakeRequestedAt == nil || got.Status != StatusWaitingDecision {
		t.Fatalf("the comment should be recorded on the waiting run, not start another: %+v", got)
	}
	if _, err := cards.ServiceForGating().ResolveDecision(w.ctx, w.maya, w.pendingCards()[0].ID, "approve", nil); err != nil {
		t.Fatalf("approving: %v", err)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Posted; will correct the day.", "outcome": OutcomeBlocked}))
	w.runDue()

	calls := w.llm.calls()
	resumed := requestText(t, calls[len(calls)-1])
	if !strings.Contains(resumed, "While you were waiting") || !strings.Contains(resumed, "WAIT-IT-MOVED-TO-FRIDAY") {
		t.Error("the resumed run should be shown what was written while it waited")
	}
	if strings.Contains(resumed, "While you were waiting, this was added to the task. Take it into account before you carry on:\\nKit") {
		t.Error("the resume note should carry people's entries, not the agent's own")
	}
	// It saw the comment, so there is nothing to follow up.
	if got := w.onlyRun(); got.Status != StatusCompleted || got.WakeRequestedAt != nil {
		t.Errorf("run = %+v, want completed with the wake cleared and no second run", got)
	}
}

// Review item 3b. Unblocking an agent's task without a comment used to
// wake nothing.
func TestWake_ReopeningABlockedTaskWakesItsAgent(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Writer")
	tk := w.assign("Write", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Need the date.", "outcome": OutcomeBlocked}))
	w.runDue()

	// Editing a blocked task without unblocking it is not a wake.
	if _, err := task.Service().Update(w.ctx, w.maya, tk.ID, task.UpdateInput{Description: ptr("The date is Friday.")}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if n := len(w.runs()); n != 1 {
		t.Fatalf("runs = %d after an edit, want 1", n)
	}
	if _, err := task.Service().Update(w.ctx, w.maya, tk.ID, task.UpdateInput{Status: ptr("open")}); err != nil {
		t.Fatalf("unblock: %v", err)
	}
	runs := w.runs()
	if len(runs) != 2 || runs[1].Status != StatusQueued || runs[1].Trigger != TriggerTask ||
		runs[1].RequestedBy == nil || *runs[1].RequestedBy != w.maya.UserID {
		t.Fatalf("unblocking should queue a run asked for by Maya, got %+v", runs)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Written for Friday.", "outcome": OutcomeDone}))
	w.runDue()
	calls := w.llm.calls()
	again := requestText(t, calls[len(calls)-1])
	if !strings.Contains(again, "back on your desk") || !strings.Contains(again, "The date is Friday.") {
		t.Error("the run after an unblock should say the task is back and show it as it stands")
	}

	// Reopening a closed task wakes it too; the agent moving its own task
	// never does.
	if _, err := task.Service().Update(w.ctx, w.maya, tk.ID, task.UpdateInput{Status: ptr("open")}); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if runs := w.runs(); len(runs) != 3 || runs[2].Status != StatusQueued {
		t.Fatalf("reopening a done task should queue a run, got %+v", runs)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Blocked again.", "outcome": OutcomeBlocked}))
	w.runDue()
	if _, err := task.Service().Update(w.ctx, w.callerFor(a.UserID), tk.ID, task.UpdateInput{Status: ptr("open")}); err != nil {
		t.Fatalf("agent reopening its own task: %v", err)
	}
	if n := len(w.runs()); n != 3 {
		t.Errorf("runs = %d, want 3: an agent unblocking its own task must not wake itself", n)
	}
}

// Review item 4. Kit shutting down mid-run cancels the scheduler's
// context; the writes that record the outcome used that same context, so
// they failed and the run stayed 'running' for good.
func TestRun_ShutdownMidRunIsRecordedNotLeftRunning(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	tk := w.assign("Write a post", a.UserID)
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	w.llm.onCall = func(int) { cancel() } // "Kit is shutting down"
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "x", "outcome": OutcomeDone}))
	w.sched.ProcessDueTasksForTenantForTest(ctx, w.tenant.ID)
	w.llm.onCall = nil

	run := w.onlyRun()
	if run.Status != StatusFailed || !strings.Contains(run.Error, "interrupted") {
		t.Fatalf("run after a shutdown = %s / %q, want failed as interrupted, not left live", run.Status, run.Error)
	}
	got, events := w.taskNow(tk.ID)
	if notes := commentsBy(events, a.UserID); got.Status != "blocked" || len(notes) != 1 || !strings.Contains(notes[0], "interrupted") {
		t.Errorf("task = %s, notes %q; want blocked with a note saying the run was interrupted", got.Status, notes)
	}
	job, err := models.GetJob(w.ctx, w.pool, w.tenant.ID, *run.JobID)
	if err != nil || job.Status != models.JobStatusCompleted {
		t.Errorf("job = %+v err=%v, want released as completed", job, err)
	}
	// The task's live slot is free again.
	if err := task.Service().AddComment(w.ctx, w.maya, tk.ID, "try again"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if runs := w.runs(); len(runs) != 2 || runs[1].Status != StatusQueued {
		t.Errorf("a later comment should queue a run, got %+v", runs)
	}
}

// Review item 4, the hard-kill case: nothing ran at all after the process
// died, so the run and its job are both still 'running'.
func TestSweep_FailsRunsLeftRunningByAKilledProcess(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	stuck := w.assign("Write a post", a.UserID)
	fresh := w.assign("Write another", a.UserID)
	runs := w.runs()
	leave := func(r Run, claimedAgo time.Duration) {
		if _, err := w.pool.Exec(w.ctx, `UPDATE jobs SET status = 'running', claimed_at = $3 WHERE tenant_id = $1 AND id = $2`,
			w.tenant.ID, *r.JobID, time.Now().Add(-claimedAgo)); err != nil {
			t.Fatalf("marking job running: %v", err)
		}
		if _, err := w.pool.Exec(w.ctx, `UPDATE agent_runs SET status = 'running', started_at = now() WHERE tenant_id = $1 AND id = $2`,
			w.tenant.ID, r.ID); err != nil {
			t.Fatalf("marking run running: %v", err)
		}
	}
	byTask := map[string]Run{}
	for _, r := range runs {
		byTask[r.TaskID.String()] = r
	}
	leave(byTask[stuck.ID.String()], StuckRunAfter+time.Minute)
	leave(byTask[fresh.ID.String()], StuckRunAfter-time.Minute) // could still be working

	// Until the sweep, the stuck run swallows every wake.
	if err := task.Service().AddComment(w.ctx, w.maya, stuck.ID, "hello? any progress?"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	n, err := w.svc.FailStuckRuns(w.ctx, w.tenant.ID, time.Now().Add(-StuckRunAfter))
	if err != nil || n != 1 {
		t.Fatalf("FailStuckRuns = %d, %v; want exactly the stuck one", n, err)
	}
	if StuckRunAfter != 15*time.Minute {
		t.Errorf("StuckRunAfter = %s, want 15 minutes", StuckRunAfter)
	}

	after, _ := getRun(w.ctx, w.pool, w.tenant.ID, byTask[stuck.ID.String()].ID)
	if after.Status != StatusFailed || !strings.Contains(after.Error, "interrupted") {
		t.Errorf("stuck run = %s / %q, want failed as interrupted", after.Status, after.Error)
	}
	job, _ := models.GetJob(w.ctx, w.pool, w.tenant.ID, *after.JobID)
	if job.Status != models.JobStatusCompleted {
		t.Errorf("stuck run's job = %s, want completed so it is not claimed again", job.Status)
	}
	_, events := w.taskNow(stuck.ID)
	if notes := commentsBy(events, a.UserID); len(notes) != 1 || !strings.Contains(notes[0], "interrupted") {
		t.Errorf("the task should say the run was interrupted, got %q", notes)
	}
	// The comment that arrived while it was stuck now gets its run.
	var followUps int
	for _, r := range w.runs() {
		if r.TaskID != nil && *r.TaskID == stuck.ID && r.Status == StatusQueued && r.Trigger == TriggerComment {
			followUps++
		}
	}
	if followUps != 1 {
		t.Errorf("follow-up runs on the stuck task = %d, want 1", followUps)
	}
	still, _ := getRun(w.ctx, w.pool, w.tenant.ID, byTask[fresh.ID.String()].ID)
	if still.Status != StatusRunning {
		t.Errorf("a run claimed under an hour ago = %s, want left alone", still.Status)
	}
	// Another tenant's sweep doesn't reach in.
	other := newWorld(t)
	if n, err := other.svc.FailStuckRuns(other.ctx, other.tenant.ID, time.Now().Add(time.Hour)); err != nil || n != 0 {
		t.Errorf("another tenant's sweep failed %d runs (err %v)", n, err)
	}
}

// waitingOnCard leaves an agent with one run parked on a post_to_channel
// approval card and returns the agent and its task.
func waitingOnCard(t *testing.T, w *world) (*AgentDetail, *task.Task) {
	t.Helper()
	a := w.agent("Promo Poster", "post_to_channel", "list_tasks")
	tk := w.assign("Announce", a.UserID)
	w.llm.script(callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "hi"}))
	w.runDue()
	if len(w.pendingCards()) != 1 || w.onlyRun().Status != StatusWaitingDecision {
		t.Fatalf("setup: want one pending card and a waiting run")
	}
	return a, tk
}

// assertWithdrawn checks that the pending card is gone and can't be
// approved, the run has ended and the task says why.
func assertWithdrawn(t *testing.T, w *world, a *AgentDetail, tk *task.Task, card pendingCard, why string) {
	t.Helper()
	if n := len(w.pendingCards()); n != 0 {
		t.Errorf("%d approval cards still pending", n)
	}
	if _, err := cards.ServiceForGating().ResolveDecision(w.ctx, w.maya, card.ID, "approve", noDM{}); err == nil {
		t.Error("the withdrawn card could still be approved")
	}
	if len(w.slack.Captured) != 0 {
		t.Errorf("the call ran anyway: %+v", w.slack.Captured)
	}
	run := w.runs()[0]
	if run.Status != StatusFailed || !strings.Contains(run.Error, why) {
		t.Errorf("run = %s / %q, want failed mentioning %q", run.Status, run.Error, why)
	}
	got, events := w.taskNow(tk.ID)
	notes := commentsBy(events, a.UserID)
	if got.Status != "blocked" || len(notes) == 0 || !strings.Contains(notes[len(notes)-1], why) {
		t.Errorf("task = %s, notes %q; want blocked with a note mentioning %q", got.Status, notes, why)
	}
}

// Review item 6. Revoking the tool, disabling the agent or deleting it
// used to leave the pending approval card approvable: the check at
// approval read the policy frozen on the run's job.
func TestAdmin_RevokingAToolCancelsItsPendingApprovals(t *testing.T) {
	w := newWorld(t)
	a, tk := waitingOnCard(t, w)
	card := w.pendingCards()[0]
	queued := w.assign("Announce again", a.UserID) // a second run, not started yet

	// Revoking an unrelated tool leaves the card alone.
	if _, err := w.svc.RevokeTool(w.ctx, w.admin, a.Name, "list_tasks"); err != nil {
		t.Fatalf("revoking list_tasks: %v", err)
	}
	if len(w.pendingCards()) != 1 || w.runs()[0].Status != StatusWaitingDecision {
		t.Fatal("revoking a different tool must not cancel the card")
	}
	if _, err := w.svc.RevokeTool(w.ctx, w.admin, a.Name, "post_to_channel"); err != nil {
		t.Fatalf("revoking post_to_channel: %v", err)
	}
	assertWithdrawn(t, w, a, tk, card, "post_to_channel was taken away")

	// The run that was only queued starts without the tool.
	var queuedRun Run
	for _, r := range w.runs() {
		if *r.TaskID == queued.ID {
			queuedRun = r
		}
	}
	job, err := models.GetJob(w.ctx, w.pool, w.tenant.ID, *queuedRun.JobID)
	if err != nil {
		t.Fatalf("loading queued job: %v", err)
	}
	policy, err := models.ParseConfigPolicy(job.Config)
	if err != nil || policy == nil || policy.ForcesGate("post_to_channel") || policy.AllowedTools == nil {
		t.Fatalf("queued run's policy = %+v err=%v", policy, err)
	}
	for _, gone := range []string{"post_to_channel", "list_tasks"} {
		for _, name := range *policy.AllowedTools {
			if name == gone {
				t.Errorf("a run queued before the revoke still allows %s", gone)
			}
		}
	}
	w.llm.script(
		callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "again"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Can't post.", "outcome": OutcomeBlocked}),
	)
	w.runDue()
	if len(w.pendingCards()) != 0 || len(w.slack.Captured) != 0 {
		t.Error("the queued run used a tool revoked before it started")
	}
}

func TestAdmin_DisablingAnAgentCancelsItsPendingApprovals(t *testing.T) {
	w := newWorld(t)
	a, tk := waitingOnCard(t, w)
	card := w.pendingCards()[0]
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disabling: %v", err)
	}
	assertWithdrawn(t, w, a, tk, card, "was disabled")
}

func TestAdmin_DeletingAnAgentCancelsItsCardsAndEndsItsRuns(t *testing.T) {
	w := newWorld(t)
	a, tk := waitingOnCard(t, w)
	card := w.pendingCards()[0]
	queued := w.assign("Announce again", a.UserID)
	if _, err := w.svc.Delete(w.ctx, w.admin, a.Name); err != nil {
		t.Fatalf("deleting: %v", err)
	}
	assertWithdrawn(t, w, a, tk, card, "was deleted")
	for _, r := range w.runs() {
		if r.IsLive() {
			t.Errorf("run %s is still %s after its agent was deleted", r.ID, r.Status)
		}
	}
	got, events := w.taskNow(queued.ID)
	if notes := commentsBy(events, a.UserID); got.Status != "blocked" || len(notes) != 1 {
		t.Errorf("the queued task = %s, notes %q; want blocked with a note", got.Status, notes)
	}
	calls := len(w.llm.calls())
	w.runDue()
	if len(w.llm.calls()) != calls {
		t.Error("a deleted agent's queued run still called the model")
	}
}

// Review item 7. A task closed while its run is mid-flight: the close
// hook finds nothing waiting, and the gate card the run files afterwards
// used to stay pending for a week.
func TestRun_GateFiledAfterTheTaskWasClosedIsCancelled(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Poster", "post_to_channel", "get_task")
	tk := w.assign("Announce", a.UserID)
	w.llm.script(
		callTool("get_task", map[string]any{"task_id": tk.ID.String()}),
		callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "late"}),
	)
	w.llm.onCall = func(n int) {
		if n == 2 { // a person cancels the task while the run is working
			if _, err := task.Service().Cancel(w.ctx, w.maya, tk.ID); err != nil {
				t.Errorf("cancel: %v", err)
			}
		}
	}
	w.runDue()
	w.llm.onCall = nil

	if n := len(w.pendingCards()); n != 0 {
		t.Errorf("%d approval cards pending for a cancelled task", n)
	}
	run := w.onlyRun()
	if run.IsLive() || run.Status != StatusCompleted || !strings.Contains(run.Summary, "task was closed") {
		t.Errorf("run = %s / %q, want ended because the task was closed", run.Status, run.Summary)
	}
	if got, _ := w.taskNow(tk.ID); got.Status != "cancelled" {
		t.Errorf("task = %s, want still cancelled", got.Status)
	}
	if len(w.slack.Captured) != 0 {
		t.Errorf("nothing may be posted for a cancelled task: %+v", w.slack.Captured)
	}
}
