package agents

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
)

func TestRun_FinishReassignToPersonWritesCommentAndHandsOver(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	tk := w.assign("Draft the trivia post", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{
		"summary": "Draft is ready for review: 'Trivia, Thursday at 7.'", "outcome": OutcomeReassign, "next_assignee": "Maya Marketing",
	}))
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusCompleted {
		t.Fatalf("run = %s (error %q), want completed", run.Status, run.Error)
	}
	got, events := w.taskNow(tk.ID)
	if got.AssigneeUserID == nil || *got.AssigneeUserID != w.maya.UserID {
		t.Errorf("task assignee = %v, want Maya", got.AssigneeUserID)
	}
	if got.Status == "done" || got.Status == "blocked" {
		t.Errorf("a reassigned task stays open, got %s", got.Status)
	}
	if c := commentsBy(events, a.UserID); !slices.Equal(c, []string{"Draft is ready for review: 'Trivia, Thursday at 7.'"}) {
		t.Errorf("summary comment = %q", c)
	}
	// Maya is a person: nothing more is queued, and her comments on her
	// own task wake nobody.
	if err := task.Service().AddComment(w.ctx, w.maya, tk.ID, "Looks good."); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if n := len(w.runs()); n != 1 {
		t.Errorf("runs = %d, want 1", n)
	}
}

func TestRun_FinishReassignToAnotherAgentIsTheHandoff(t *testing.T) {
	w := newWorld(t)
	writer := w.agent("Promo Writer")
	editor := w.agent("Promo Editor")
	chef := w.agent("Menu Bot")
	if _, err := w.svc.SetRoles(w.ctx, w.admin, chef.Name, []string{"kitchen"}); err != nil {
		t.Fatalf("roles: %v", err)
	}
	tk := w.assign("Draft and polish the trivia post", writer.UserID)

	// Handing to an agent outside the task's role is refused, and a
	// refused finish does not end the run: the agent gets to try again.
	w.llm.script(
		callTool(toolFinishTaskRun, map[string]any{"summary": "Draft done.", "outcome": OutcomeReassign, "next_assignee": "Menu Bot"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Draft done; please polish.", "outcome": OutcomeReassign, "next_assignee": "Promo Editor"}),
	)
	w.runDue()

	calls := w.llm.calls()
	if len(calls) != 2 {
		t.Fatalf("model calls = %d, want 2: the refused finish must come back to the agent", len(calls))
	}
	if retry := requestText(t, calls[1]); !strings.Contains(retry, "doesn't work in the role") {
		t.Errorf("the agent should be told why the handoff was refused")
	}
	runs := w.runs()
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want the writer's and a queued one for the editor: %+v", len(runs), runs)
	}
	if runs[0].Status != StatusCompleted || runs[0].AgentUserID != writer.UserID {
		t.Errorf("writer's run = %+v", runs[0])
	}
	next := runs[1]
	if next.AgentUserID != editor.UserID || next.Status != StatusQueued || next.Trigger != TriggerTask {
		t.Errorf("handoff run = %+v, want queued for the editor", next)
	}
	if next.RequestedBy == nil || *next.RequestedBy != writer.UserID {
		t.Errorf("handoff requested_by = %v, want the writer agent", next.RequestedBy)
	}
	got, _ := w.taskNow(tk.ID)
	if got.AssigneeUserID == nil || *got.AssigneeUserID != editor.UserID {
		t.Errorf("task assignee = %v, want the editor", got.AssigneeUserID)
	}

	// The editor's run starts from the writer's summary in the log.
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Polished.", "outcome": OutcomeDone}))
	w.runDue()
	calls = w.llm.calls()
	editorSaw := requestText(t, calls[len(calls)-1])
	if !strings.Contains(editorSaw, "You are Promo Editor") || !strings.Contains(editorSaw, "Draft done; please polish.") {
		t.Errorf("the editor's run should carry its own identity and the writer's summary")
	}
	if got, _ := w.taskNow(tk.ID); got.Status != "done" {
		t.Errorf("task = %s, want done", got.Status)
	}
}

func TestRun_EndingWithoutFinishLeavesFallbackCommentAndBlocks(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	tk := w.assign("Draft the trivia post", a.UserID)
	w.llm.script(say("Here is the post: Trivia, Thursday at 7."))
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusFailed || run.Error != "ended without finish_task_run" || run.FinishedAt == nil {
		t.Fatalf("run = %s / %q, want failed: ended without finish_task_run", run.Status, run.Error)
	}
	got, events := w.taskNow(tk.ID)
	if got.Status != "blocked" || got.BlockedReason != "Agent stopped without finishing" {
		t.Errorf("task = %s / %q, want blocked", got.Status, got.BlockedReason)
	}
	notes := commentsBy(events, a.UserID)
	if len(notes) != 1 || !strings.Contains(notes[0], "stopped without finishing") ||
		!strings.Contains(notes[0], "Here is the post: Trivia, Thursday at 7.") {
		t.Errorf("fallback comment should say what happened and keep what the agent said, got %q", notes)
	}
	if n := len(w.runs()); n != 1 {
		t.Errorf("the fallback comment must not wake the agent again, runs = %d", n)
	}
}

func TestRun_TurnLimitStopsWithSummaryAndBlocks(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "add_task_comment")
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{MaxTurnsPerRun: ptr(2)}); err != nil {
		t.Fatalf("setting limit: %v", err)
	}
	tk := w.assign("Draft the trivia post", a.UserID)
	note := func(s string) map[string]any { return map[string]any{"task_id": tk.ID.String(), "content": s} }
	w.llm.script(
		callTool("add_task_comment", note("Idea one.")),
		callTool("add_task_comment", note("Idea two.")),
		say("Done: two ideas noted. Left: pick one and write the post."),
		callTool("add_task_comment", note("must never run")),
	)
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusStoppedLimit {
		t.Fatalf("run = %s (error %q), want stopped_limit", run.Status, run.Error)
	}
	if run.Summary != "Done: two ideas noted. Left: pick one and write the post." {
		t.Errorf("run summary = %q, want the agent's own account", run.Summary)
	}
	calls := w.llm.calls()
	if len(calls) != 3 {
		t.Fatalf("model calls = %d, want 3: two turns and one summary call", len(calls))
	}
	if !strings.Contains(requestText(t, calls[2]), "used all 2 turns") {
		t.Errorf("the summary call should say the limit was reached")
	}
	if run.InputTokens != 3000 {
		t.Errorf("the summary call's usage should be counted: input tokens = %d", run.InputTokens)
	}
	got, events := w.taskNow(tk.ID)
	if got.Status != "blocked" || got.BlockedReason != "Agent stopped at its turn limit" {
		t.Errorf("task = %s / %q, want blocked at the limit", got.Status, got.BlockedReason)
	}
	notes := commentsBy(events, a.UserID)
	if len(notes) != 3 || !strings.Contains(notes[2], "limit of 2 turns") ||
		!strings.Contains(notes[2], "Left: pick one and write the post.") {
		t.Errorf("the limit comment should carry the summary, got %q", notes)
	}
}

func TestRun_ReadAndInternalToolsNeverFileACard(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "list_tasks", "get_task", "add_task_comment", "save_memory", "create_task")
	tk := w.assign("Look around and take notes", a.UserID)
	w.llm.script(
		callTool("list_tasks", map[string]any{}),
		callTool("get_task", map[string]any{"task_id": tk.ID.String()}),
		callTool("add_task_comment", map[string]any{"task_id": tk.ID.String(), "content": "Noted."}),
		callTool("create_task", map[string]any{"title": "Follow up next week", "role_scope": roleMarketing}),
		// Not granted: refused outright, not gated.
		callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "hi"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "All noted.", "outcome": OutcomeDone}),
	)
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusCompleted || run.WaitingSince != nil {
		t.Fatalf("run = %s (error %q), want completed without ever waiting", run.Status, run.Error)
	}
	var cardCount int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*) FROM app_cards WHERE tenant_id = $1`, w.tenant.ID).Scan(&cardCount); err != nil {
		t.Fatalf("counting cards: %v", err)
	}
	if cardCount != 0 {
		t.Errorf("read and internal tools filed %d cards, want 0", cardCount)
	}
	calls := w.llm.calls()
	if len(calls) != 6 {
		t.Fatalf("model calls = %d, want 6", len(calls))
	}
	if slices.Contains(offered(calls[0]), "post_to_channel") {
		t.Error("an ungranted tool must not be offered to the model")
	}
	if !strings.Contains(requestText(t, calls[5]), "unknown tool: post_to_channel") || len(w.slack.Captured) != 0 {
		t.Errorf("an ungranted external tool must be refused as unknown, not gated or run")
	}
	tasks, err := task.Service().List(w.ctx, w.admin, task.TaskFilters{})
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if !slices.ContainsFunc(tasks, func(x task.Task) bool { return x.Title == "Follow up next week" }) {
		t.Error("the internal create_task should have run without approval")
	}
}

func TestRun_ReplyInThreadPostsToOriginThreadAndDoesNotEndTheRun(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	tk, err := task.Service().Create(w.ctx, w.maya, task.CreateInput{
		Title: "Answer in the thread", RoleName: roleMarketing, AssigneeUserID: &a.UserID,
		OriginSlackChannel: "C0ASKED", OriginSlackThreadTS: "1700000000.000100",
	})
	if err != nil {
		t.Fatalf("creating task: %v", err)
	}
	w.llm.script(
		callTool(toolReplyInThread, map[string]any{"text": "On it."}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Replied in the thread.", "outcome": OutcomeDone}),
	)
	w.runDue()

	if run := w.onlyRun(); run.Status != StatusCompleted {
		t.Fatalf("run = %s (error %q), want completed", run.Status, run.Error)
	}
	calls := w.llm.calls()
	if len(calls) != 2 {
		t.Fatalf("model calls = %d, want 2: a Slack post must not end an agent's run", len(calls))
	}
	if !slices.Contains(offered(calls[0]), toolReplyInThread) {
		t.Error("a task with an origin thread should offer reply_in_thread")
	}
	if len(w.slack.Captured) != 1 || w.slack.Captured[0].Channel != "C0ASKED" ||
		w.slack.Captured[0].ThreadTS != "1700000000.000100" || w.slack.Captured[0].Text != "On it." {
		t.Errorf("reply should go to the origin thread only, got %+v", w.slack.Captured)
	}
	if len(w.pendingCards()) != 0 {
		t.Error("replying where you were asked needs no approval")
	}
	if got, _ := w.taskNow(tk.ID); got.Status != "done" {
		t.Errorf("task = %s, want done", got.Status)
	}
}

func TestRun_DeclinedApprovalResumesAndTheCallNeverRuns(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Poster", "post_to_channel")
	tk := w.assign("Announce trivia", a.UserID)
	w.llm.script(callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Trivia!"}))
	w.runDue()
	card := w.pendingCards()[0]

	if _, err := cards.ServiceForGating().ResolveDecision(w.ctx, w.maya, card.ID, "skip", nil); err != nil {
		t.Fatalf("skipping: %v", err)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "The post was declined; not sent.", "outcome": OutcomeBlocked}))
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusCompleted {
		t.Fatalf("run = %s (error %q): a declined approval must resume the run, not strand it", run.Status, run.Error)
	}
	if len(w.slack.Captured) != 0 {
		t.Errorf("a declined call must never run, got %+v", w.slack.Captured)
	}
	calls := w.llm.calls()
	if len(calls) != 2 || !strings.Contains(requestText(t, calls[1]), "was resolved with option") ||
		!strings.Contains(requestText(t, calls[1]), "Don't post") {
		t.Errorf("the resumed run should be told the card was declined")
	}
	if got, _ := w.taskNow(tk.ID); got.Status != "blocked" {
		t.Errorf("task = %s, want blocked", got.Status)
	}
}

func TestExpiry_SevenDayOldApprovalIsCancelledAndTaskBlocked(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Poster", "post_to_channel")
	stale := w.assign("Announce trivia", a.UserID)
	fresh := w.assign("Announce bingo", a.UserID)
	w.llm.script(
		callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Trivia!"}),
		callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Bingo!"}),
	)
	w.runDue()
	w.runDue()
	runs := w.runs()
	if len(runs) != 2 || runs[0].Status != StatusWaitingDecision || runs[1].Status != StatusWaitingDecision {
		t.Fatalf("setup: want two waiting runs, got %+v", runs)
	}
	byTask := map[uuid.UUID]Run{*runs[0].TaskID: runs[0], *runs[1].TaskID: runs[1]}
	backdate := func(r Run, age time.Duration) {
		if _, err := w.pool.Exec(w.ctx, `UPDATE agent_runs SET waiting_since = $3 WHERE tenant_id = $1 AND id = $2`,
			w.tenant.ID, r.ID, time.Now().Add(-age)); err != nil {
			t.Fatalf("backdating: %v", err)
		}
	}
	backdate(byTask[stale.ID], ApprovalExpiry+time.Hour)
	backdate(byTask[fresh.ID], ApprovalExpiry-time.Hour)

	n, err := w.svc.ExpireWaitingRuns(w.ctx, w.tenant.ID, time.Now().Add(-ApprovalExpiry))
	if err != nil || n != 1 {
		t.Fatalf("ExpireWaitingRuns = %d, %v; want exactly the stale one", n, err)
	}
	if ApprovalExpiry != 7*24*time.Hour {
		t.Errorf("ApprovalExpiry = %s, want 7 days", ApprovalExpiry)
	}

	expired, err := getRun(w.ctx, w.pool, w.tenant.ID, byTask[stale.ID].ID)
	if err != nil || expired.Status != StatusFailed || expired.Error != "approval expired" {
		t.Errorf("stale run = %+v err=%v, want failed: approval expired", expired, err)
	}
	got, events := w.taskNow(stale.ID)
	if got.Status != "blocked" || got.BlockedReason != "Approval expired" {
		t.Errorf("stale task = %s / %q, want blocked", got.Status, got.BlockedReason)
	}
	if notes := commentsBy(events, a.UserID); len(notes) != 1 || !strings.Contains(notes[0], "unanswered for 7 days") {
		t.Errorf("stale task should say the approval expired, got %q", notes)
	}
	pending := w.pendingCards()
	if len(pending) != 1 || *pending[0].JobID != *byTask[fresh.ID].JobID {
		t.Fatalf("only the fresh run's card should stay pending, got %+v", pending)
	}
	still, _ := getRun(w.ctx, w.pool, w.tenant.ID, byTask[fresh.ID].ID)
	if still.Status != StatusWaitingDecision {
		t.Errorf("a run waiting under 7 days = %s, want still waiting", still.Status)
	}
	if untouched, _ := w.taskNow(fresh.ID); untouched.Status == "blocked" {
		t.Error("the fresh task must not be blocked")
	}
	if len(w.slack.Captured) != 0 {
		t.Errorf("an expired call must never run")
	}
}

func TestPrune_KeepsWaitingRunsAndSessions(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Poster", "post_to_channel")
	doneTask := w.assign("Finished long ago", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}))
	w.runDue()
	waitTask := w.assign("Waiting on approval", a.UserID)
	w.llm.script(callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Trivia!"}))
	w.runDue()

	runs := w.runs()
	byTask := map[uuid.UUID]Run{*runs[0].TaskID: runs[0], *runs[1].TaskID: runs[1]}
	finished, waiting := byTask[doneTask.ID], byTask[waitTask.ID]
	if finished.Status != StatusCompleted || waiting.Status != StatusWaitingDecision {
		t.Fatalf("setup: finished=%s waiting=%s", finished.Status, waiting.Status)
	}
	// Make both a month old.
	month := time.Now().Add(-30 * 24 * time.Hour)
	if _, err := w.pool.Exec(w.ctx, `
		UPDATE agent_runs SET created_at = $2, started_at = $2,
			finished_at = CASE WHEN finished_at IS NULL THEN NULL ELSE $2::timestamptz END,
			waiting_since = CASE WHEN waiting_since IS NULL THEN NULL ELSE $2::timestamptz END
		WHERE tenant_id = $1`, w.tenant.ID, month); err != nil {
		t.Fatalf("backdating runs: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE jobs SET last_run_at = $2, created_at = $2 WHERE tenant_id = $1 AND job_type = 'agent_task'`,
		w.tenant.ID, month); err != nil {
		t.Fatalf("backdating jobs: %v", err)
	}
	count := func(q string, args ...any) int {
		var n int
		if err := w.pool.QueryRow(w.ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	events := func(r Run) int {
		return count(`SELECT count(*) FROM session_events WHERE tenant_id = $1 AND session_id = $2`, w.tenant.ID, *r.SessionID)
	}
	job := func(r Run) int {
		return count(`SELECT count(*) FROM jobs WHERE tenant_id = $1 AND id = $2`, w.tenant.ID, *r.JobID)
	}
	if events(finished) == 0 || events(waiting) == 0 || job(finished) != 1 || job(waiting) != 1 {
		t.Fatalf("setup: both runs should have a transcript and a job")
	}

	now := time.Now()
	res, err := Prune(w.ctx, w.pool, w.tenant.ID, now.Add(-TranscriptRetention), now.Add(-RunRetention))
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if res.Events == 0 || res.Jobs != 1 || res.Runs != 0 {
		t.Errorf("prune result = %+v, want the finished run's transcript and job, and no run rows", res)
	}
	if events(finished) != 0 || job(finished) != 0 {
		t.Error("a finished run older than 7 days should lose its transcript and job")
	}
	if events(waiting) == 0 || job(waiting) != 1 {
		t.Error("a run waiting on an approval must keep its transcript and job, however old")
	}
	if n := count(`SELECT count(*) FROM sessions WHERE tenant_id = $1 AND id = ANY($2)`,
		w.tenant.ID, []uuid.UUID{*finished.SessionID, *waiting.SessionID}); n != 2 {
		t.Errorf("session rows kept = %d, want 2", n)
	}
	if n := len(w.runs()); n != 2 {
		t.Errorf("agent_runs rows = %d, want both kept for 90 days", n)
	}

	// The kept run can still be approved and resumed after the prune.
	if _, err := cards.ServiceForGating().ResolveDecision(w.ctx, w.maya, w.pendingCards()[0].ID, "approve", nil); err != nil {
		t.Fatalf("approving after prune: %v", err)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Posted.", "outcome": OutcomeDone}))
	w.runDue()
	if r, _ := getRun(w.ctx, w.pool, w.tenant.ID, waiting.ID); r.Status != StatusCompleted {
		t.Errorf("waiting run after approval = %s (error %q), want completed", r.Status, r.Error)
	}

	// Past 90 days the audit row goes too; a live run still would not.
	res, err = Prune(w.ctx, w.pool, w.tenant.ID, now.Add(-TranscriptRetention), now.Add(-29*24*time.Hour))
	if err != nil || res.Runs != 1 {
		t.Errorf("prune past run retention = %+v err=%v, want 1 run row deleted", res, err)
	}
	left := w.runs()
	if len(left) != 1 || left[0].ID != waiting.ID {
		t.Errorf("only the recently finished run should be left, got %+v", left)
	}
	if RunRetention != 90*24*time.Hour || TranscriptRetention != 7*24*time.Hour {
		t.Errorf("retention = %s / %s, want 90 days / 7 days", RunRetention, TranscriptRetention)
	}
}

func TestRun_JobsAreHiddenFromJobListingsAndInterruptedRunsFail(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	tk := w.assign("Draft the trivia post", a.UserID)
	run := w.onlyRun()

	all, err := models.ListAllJobs(w.ctx, w.pool, w.tenant.ID)
	if err != nil {
		t.Fatalf("ListAllJobs: %v", err)
	}
	mine, err := models.ListJobsForContext(w.ctx, w.pool, w.tenant.ID, w.admin.UserID, w.admin.RoleIDs)
	if err != nil {
		t.Fatalf("ListJobsForContext: %v", err)
	}
	for _, j := range append(all, mine...) {
		if j.JobType == models.JobTypeAgentTask {
			t.Errorf("agent_task job %s shows up in a job listing", j.ID)
		}
	}
	job, err := models.GetJob(w.ctx, w.pool, w.tenant.ID, *run.JobID)
	if err != nil || job == nil {
		t.Fatalf("run's job: %v", err)
	}
	if job.JobType != models.JobTypeAgentTask || job.Lane != models.JobLaneAgent || !job.RunOnce || job.CreatedBy != a.UserID {
		t.Errorf("run job = %+v, want a run-once agent_task in the agent lane, created by the agent", job)
	}

	// A run found already 'running' when its job is claimed after the
	// stuck-row recovery handed the job back was cut off mid-flight (Kit
	// restarted). It is failed, not replayed.
	if _, err := w.pool.Exec(w.ctx, `UPDATE agent_runs SET status = 'running' WHERE tenant_id = $1 AND id = $2`, w.tenant.ID, run.ID); err != nil {
		t.Fatalf("marking running: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE jobs SET recovered_at = now() WHERE tenant_id = $1 AND id = $2`, w.tenant.ID, *run.JobID); err != nil {
		t.Fatalf("marking the job recovered: %v", err)
	}
	w.runDue()
	if n := len(w.llm.calls()); n != 0 {
		t.Errorf("an interrupted run must not call the model again, got %d calls", n)
	}
	after := w.onlyRun()
	if after.Status != StatusFailed || !strings.Contains(after.Error, "interrupted") {
		t.Errorf("interrupted run = %s / %q, want failed", after.Status, after.Error)
	}
	if got, _ := w.taskNow(tk.ID); got.Status != "blocked" {
		t.Errorf("task = %s, want blocked", got.Status)
	}
	if done, _ := models.GetJob(w.ctx, w.pool, w.tenant.ID, *run.JobID); done.Status != models.JobStatusCompleted {
		t.Errorf("job status = %s, want completed so it is not claimed again", done.Status)
	}
}
