package agents

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// finishBlocked scripts a one-call run that ends blocked, leaving the task
// open and still on the agent's desk.
func finishBlocked(w *world, why string) {
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": why, "outcome": OutcomeBlocked}))
	w.runDue()
}

func TestWake_AssignRoleChecks(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	ts := task.Service()
	create := func(c *services.Caller, role string) error {
		_, err := ts.Create(w.ctx, c, task.CreateInput{Title: "Do a thing", RoleName: role, AssigneeUserID: &a.UserID})
		return err
	}

	// Maya shares the agent's marketing role: allowed, and a run is queued.
	if err := create(w.maya, roleMarketing); err != nil {
		t.Fatalf("a teammate in the agent's role assigning: %v", err)
	}
	// An admin doesn't need to share a role.
	if err := create(w.admin, roleMarketing); err != nil {
		t.Fatalf("admin assigning: %v", err)
	}
	if n := len(w.runs()); n != 2 {
		t.Fatalf("runs = %d, want 2 (one per assigned task)", n)
	}

	// The task's role has to be one of the agent's, even for an admin.
	if err := create(w.admin, "kitchen"); err == nil || !strings.Contains(err.Error(), "doesn't work in the role") {
		t.Errorf("assigning a kitchen task to a marketing agent: err = %v, want a refusal", err)
	}
	// Omar can make a member-role task (everyone is a member, the agent
	// too), but he shares none of the agent's own roles.
	if err := create(w.omar, models.RoleMember); err == nil || !strings.Contains(err.Error(), "share one of its roles") {
		t.Errorf("an outsider assigning to the agent: err = %v, want a refusal", err)
	}
	// Same checks when an existing task is reassigned.
	open, err := ts.Create(w.ctx, w.omar, task.CreateInput{Title: "Omar's own", RoleName: models.RoleMember})
	if err != nil {
		t.Fatalf("creating unassigned task: %v", err)
	}
	if _, err := ts.Update(w.ctx, w.omar, open.ID, task.UpdateInput{NewAssigneeUserID: &a.UserID}); err == nil {
		t.Error("an outsider reassigning a task to the agent must be refused")
	}
	if got, _ := w.taskNow(open.ID); got.AssigneeUserID != nil {
		t.Error("a refused reassignment must not change the assignee")
	}
	// Maya may hand the agent a member-role task: she shares marketing.
	if _, err := ts.Update(w.ctx, w.admin, open.ID, task.UpdateInput{NewAssigneeUserID: &a.UserID}); err != nil {
		t.Errorf("admin reassigning a member-role task to the agent: %v", err)
	}
	// A disabled agent takes no new work.
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disabling: %v", err)
	}
	if err := create(w.maya, roleMarketing); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("assigning to a disabled agent: err = %v, want a refusal", err)
	}
	if n := len(w.runs()); n != 3 {
		t.Errorf("runs = %d, want 3: refused assignments must not queue runs or create tasks", n)
	}
	tasks, err := ts.List(w.ctx, w.admin, task.TaskFilters{})
	if err != nil {
		t.Fatalf("listing tasks: %v", err)
	}
	if len(tasks) != 3 {
		t.Errorf("tasks = %d, want 3: a refused assignment must not leave a task behind", len(tasks))
	}
	// Assigning to a person never involves the agents app.
	if _, err := ts.Create(w.ctx, w.omar, task.CreateInput{Title: "For Maya", RoleName: models.RoleMember, AssigneeUserID: &w.maya.UserID}); err != nil {
		t.Errorf("assigning to a person: %v", err)
	}
	if n := len(w.runs()); n != 3 {
		t.Errorf("assigning to a person queued a run")
	}
}

func TestWake_CommentRoleChecksAndSelfComments(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "add_task_comment")
	tk := w.assign("Write a post", a.UserID)
	ts := task.Service()

	// A comment while the first run is still live does not start a second.
	if err := ts.AddComment(w.ctx, w.maya, tk.ID, "one more thing"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if n := len(w.runs()); n != 1 {
		t.Fatalf("runs = %d, want 1: one live run per task", n)
	}

	// The agent's own comment and its own summary never wake it.
	w.llm.script(
		callTool("add_task_comment", map[string]any{"task_id": tk.ID.String(), "content": "Need the date."}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Blocked: what date is it on?", "outcome": OutcomeBlocked}),
	)
	w.runDue()
	if n := len(w.runs()); n != 1 {
		t.Fatalf("runs = %d, want 1: the agent's own comments must not wake it", n)
	}
	if got, _ := w.taskNow(tk.ID); got.Status != "blocked" || got.BlockedReason != "Blocked: what date is it on?" {
		t.Fatalf("task = %s / %q, want blocked with the agent's reason", got.Status, got.BlockedReason)
	}

	// Someone outside the task's role can't comment on it, so can't wake it.
	if err := ts.AddComment(w.ctx, w.omar, tk.ID, "hello?"); !errors.Is(err, services.ErrNotFound) {
		t.Errorf("outsider commenting: err = %v, want not found", err)
	}
	if n := len(w.runs()); n != 1 {
		t.Fatalf("an outsider's comment queued a run")
	}

	// A teammate's answer wakes it, as a comment-triggered run that sees
	// the whole log.
	if err := ts.AddComment(w.ctx, w.maya, tk.ID, "It's on Thursday."); err != nil {
		t.Fatalf("comment: %v", err)
	}
	runs := w.runs()
	if len(runs) != 2 || runs[1].Trigger != TriggerComment || runs[1].Status != StatusQueued {
		t.Fatalf("a teammate's comment should queue a comment run, got %+v", runs)
	}
	if runs[1].RequestedBy == nil || *runs[1].RequestedBy != w.maya.UserID {
		t.Errorf("comment run requested_by = %v, want Maya", runs[1].RequestedBy)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Posted for Thursday.", "outcome": OutcomeDone}))
	w.runDue()
	calls := w.llm.calls()
	last := requestText(t, calls[len(calls)-1])
	for _, want := range []string{"new comment on a task", "It's on Thursday.", "Need the date.", "Maya Marketing", "Promo Writer (agent)"} {
		if !strings.Contains(last, want) {
			t.Errorf("the comment run should be shown the task's log; missing %q", want)
		}
	}

	// The task is closed now; a comment on it wakes nobody.
	if err := ts.AddComment(w.ctx, w.maya, tk.ID, "thanks!"); err != nil {
		t.Fatalf("comment on closed task: %v", err)
	}
	if n := len(w.runs()); n != 2 {
		t.Errorf("a comment on a closed task queued a run")
	}
}

func TestWake_RunsPerTaskGuard(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{MaxRunsPerTask: ptr(1)}); err != nil {
		t.Fatalf("setting limit: %v", err)
	}
	tk := w.assign("Write a post", a.UserID)
	finishBlocked(w, "Need the date.")
	callsBefore := len(w.llm.calls())

	if err := task.Service().AddComment(w.ctx, w.maya, tk.ID, "Thursday."); err != nil {
		t.Fatalf("comment: %v", err)
	}
	runs := w.runs()
	if len(runs) != 2 || runs[1].Status != StatusSkippedRuns || runs[1].JobID != nil || runs[1].FinishedAt == nil {
		t.Fatalf("second wake should be recorded as skipped_runs with no job, got %+v", runs)
	}
	w.runDue()
	if len(w.llm.calls()) != callsBefore {
		t.Error("a skipped run must not call the model")
	}
	got, events := w.taskNow(tk.ID)
	if got.Status != "blocked" || !strings.Contains(got.BlockedReason, StatusSkippedRuns) {
		t.Errorf("task = %s / %q, want blocked naming the refusal", got.Status, got.BlockedReason)
	}
	notes := commentsBy(events, a.UserID)
	if len(notes) == 0 || !strings.Contains(notes[len(notes)-1], "already run 1 times") {
		t.Errorf("the task should say why the agent did not run, got %q", notes)
	}

	// A skipped run does not use up the allowance: raising the limit lets
	// the next wake through.
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{MaxRunsPerTask: ptr(2)}); err != nil {
		t.Fatalf("raising limit: %v", err)
	}
	if err := task.Service().AddComment(w.ctx, w.maya, tk.ID, "Try again."); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if runs := w.runs(); len(runs) != 3 || runs[2].Status != StatusQueued {
		t.Errorf("after raising the limit the next wake should queue, got %+v", runs)
	}
}

func TestWake_DailyBudgetGuard(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{DailyBudgetUSD: ptr(0.10)}); err != nil {
		t.Fatalf("setting budget: %v", err)
	}

	// Spend from before today doesn't count against today.
	old := &Run{ID: uuid.New(), TenantID: w.tenant.ID, AgentUserID: a.UserID, Trigger: TriggerCode, Status: StatusCompleted}
	if err := insertRun(w.ctx, w.pool, old); err != nil {
		t.Fatalf("seeding old run: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx,
		`UPDATE agent_runs SET cost_usd = 50, created_at = now() - interval '3 days' WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, old.ID); err != nil {
		t.Fatalf("backdating: %v", err)
	}

	// One run whose single model call costs more than the whole budget.
	first := w.assign("First", a.UserID)
	big := callTool(toolFinishTaskRun, map[string]any{"summary": "Need input.", "outcome": OutcomeBlocked})
	big.Usage = anthropic.Usage{InputTokens: 100_000, OutputTokens: 1_000}
	w.llm.script(big)
	w.runDue()
	ran := w.runs()[1]
	if ran.Status != StatusCompleted || ran.CostUSD <= 0.10 {
		t.Fatalf("first run should have run and cost more than the budget: %+v", ran)
	}

	second := w.assign("Second", a.UserID)
	runs := w.runs()
	skipped := runs[len(runs)-1]
	if skipped.Status != StatusSkippedBudget || skipped.JobID != nil {
		t.Fatalf("over budget, the next wake should be skipped_budget with no job, got %+v", skipped)
	}
	got, events := w.taskNow(second.ID)
	if got.Status != "blocked" {
		t.Errorf("second task status = %s, want blocked", got.Status)
	}
	if notes := commentsBy(events, a.UserID); len(notes) != 1 || !strings.Contains(notes[0], "daily budget of $0.10") {
		t.Errorf("the task should say the budget was reached, got %q", notes)
	}
	if untouched, _ := w.taskNow(first.ID); untouched.Status != "blocked" {
		t.Errorf("first task = %s", untouched.Status)
	}

	// The budget day starts at the tenant's local midnight.
	loc, _ := time.LoadLocation("America/Los_Angeles")
	at := time.Date(2024, 3, 10, 6, 30, 0, 0, time.UTC) // 22:30 on the 9th in LA
	if got, want := localMidnight("America/Los_Angeles", at), time.Date(2024, 3, 9, 0, 0, 0, 0, loc); !got.Equal(want) {
		t.Errorf("localMidnight = %s, want %s", got, want)
	}
	if got := localMidnight("", at); !got.Equal(time.Date(2024, 3, 10, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("localMidnight with no timezone = %s, want UTC midnight", got)
	}
}

func TestWake_OneLiveRunPerTask(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	tk := w.assign("Write a post", a.UserID)
	live := w.onlyRun()

	// The service declines a second live run...
	res, err := w.svc.Enqueue(w.ctx, a.UserID, tk, TriggerComment, nil)
	if err != nil || res.Run != nil {
		t.Fatalf("second enqueue: run=%v err=%v, want nothing queued", res.Run, err)
	}
	// ...and the index refuses one even if code tried to write it, in
	// every live status.
	for _, status := range []string{StatusQueued, StatusRunning, StatusWaitingDecision} {
		dup := &Run{ID: uuid.New(), TenantID: w.tenant.ID, AgentUserID: a.UserID, TaskID: &tk.ID, Trigger: TriggerTask, Status: status}
		if err := insertRun(w.ctx, w.pool, dup); !isLiveRunConflict(err) {
			t.Errorf("inserting a second live run (%s): err = %v, want the one-live-run index to refuse it", status, err)
		}
	}
	// Finished runs don't hold the slot.
	done := &Run{ID: uuid.New(), TenantID: w.tenant.ID, AgentUserID: a.UserID, TaskID: &tk.ID, Trigger: TriggerTask, Status: StatusFailed}
	if err := insertRun(w.ctx, w.pool, done); err != nil {
		t.Errorf("a finished run alongside a live one: %v", err)
	}
	if _, err := endRun(w.ctx, w.pool, w.tenant.ID, live.ID, StatusFailed, "", "test"); err != nil {
		t.Fatalf("ending run: %v", err)
	}
	if res, err := w.svc.Enqueue(w.ctx, a.UserID, tk, TriggerComment, nil); err != nil || res.Run == nil || res.Run.Status != StatusQueued {
		t.Errorf("once the live run ended a new one should queue: run=%+v err=%v", res.Run, err)
	}
}

func TestWake_ClosingTaskCancelsPendingApproval(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Poster", "post_to_channel")
	tk := w.assign("Announce trivia", a.UserID)
	w.llm.script(callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Trivia!"}))
	w.runDue()
	pending := w.pendingCards()
	if len(pending) != 1 || w.onlyRun().Status != StatusWaitingDecision {
		t.Fatalf("setup: want one pending card and a waiting run, got %d cards, run %s", len(pending), w.onlyRun().Status)
	}

	if _, err := task.Service().Cancel(w.ctx, w.maya, tk.ID, ""); err != nil {
		t.Fatalf("cancelling task: %v", err)
	}
	if n := len(w.pendingCards()); n != 0 {
		t.Errorf("closing the task should cancel its approval card, %d still pending", n)
	}
	run := w.onlyRun()
	if run.IsLive() || run.Status != StatusCompleted || !strings.Contains(run.Summary, "closed while this run was waiting") {
		t.Errorf("run after task closed = %s / %q, want ended with an explanation", run.Status, run.Summary)
	}
	// The cancelled card can't be approved afterwards, and nothing is posted.
	if _, err := cards.ServiceForGating().ResolveDecision(w.ctx, w.maya, pending[0].ID, "approve", nil); err == nil {
		t.Error("approving a cancelled card must fail")
	}
	if len(w.slack.Captured) != 0 {
		t.Errorf("the cancelled call must never run, got %+v", w.slack.Captured)
	}
	calls := len(w.llm.calls())
	w.runDue()
	if len(w.llm.calls()) != calls {
		t.Error("nothing should run after the task was closed")
	}
}
