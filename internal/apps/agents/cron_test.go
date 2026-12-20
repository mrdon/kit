package agents

// Schedules (docs/agent-swarm.md, section 8): a jobs row owned by an agent
// runs through the agent runner, fans out one run per subject, and is
// bound by the agent's budget and turn limit.

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

func TestCron_ScheduledRunGoesThroughTheAgentRunner(t *testing.T) {
	w := newWorld(t)
	noStartDelay(t)
	a := w.agent("Reporter")
	s := w.schedule(a.Name, "Write the MORNING-REPORT.", "")
	// Three fires were missed. It fires once, and next from now.
	w.makeDue(s.ID, 72*time.Hour)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Report written.", "outcome": OutcomeDone}))
	w.runDue()
	w.runDue()

	run := w.onlyRun()
	if run.Trigger != TriggerCron || run.TaskID != nil || run.OnBehalfOf != nil {
		t.Fatalf("run = trigger %q task %v subject %v, want a cron run with neither", run.Trigger, run.TaskID, run.OnBehalfOf)
	}
	if run.Status != StatusCompleted || run.Summary != "Report written." {
		t.Errorf("run status %q summary %q, want completed with the summary on the run", run.Status, run.Summary)
	}
	if run.CostUSD <= 0 || run.ScheduleJobID == nil || *run.ScheduleJobID != s.ID {
		t.Errorf("run cost %v schedule %v, want a cost and the schedule recorded", run.CostUSD, run.ScheduleJobID)
	}
	calls := w.llm.calls()
	if len(calls) != 1 {
		t.Fatalf("model calls = %d, want 1 (no catch-up for the missed fires)", len(calls))
	}
	text := requestText(t, calls[0])
	for _, want := range []string{"You are Reporter", "Write promo copy for events.", "MORNING-REPORT", "started by your schedule"} {
		if !strings.Contains(text, want) {
			t.Errorf("the run's prompt is missing %q", want)
		}
	}
	if !isAgentRun(calls[0]) {
		t.Error("a scheduled run should have finish_task_run")
	}
	j := w.job(s.ID)
	if j.Status != models.JobStatusActive || !j.NextRunAt.After(time.Now()) {
		t.Errorf("schedule status %q next %v, want active with its next fire in the future", j.Status, j.NextRunAt)
	}
	// Nothing fires again until then.
	w.runDue()
	w.runDue()
	if n := len(w.runs()); n != 1 {
		t.Errorf("runs = %d after another tick, want 1", n)
	}
}

func TestCron_ScheduledRunsUseTheTenantsKey(t *testing.T) {
	w := newWorld(t)
	noStartDelay(t)
	api := w.withKeys()
	noUnstamped := llmkeystest.WatchUnstamped(t)
	a := w.agent("Helper")
	w.people("test_people", w.maya)
	plain := w.schedule(a.Name, "Write the report.", "")
	fanned := w.schedule(a.Name, "Look after each person.", "test_people")
	done := callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone})
	w.llm.script(done, done)
	w.fire(plain)
	w.fire(fanned)

	runs := w.runs()
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(runs))
	}
	for _, r := range runs {
		if r.Status != StatusCompleted || r.KeySource != "tenant" || r.KeySuffix != "5151" {
			t.Errorf("run %q recorded key %q/%q, want completed on tenant/5151", r.Status, r.KeySource, r.KeySuffix)
		}
	}
	keys := api.seen()
	if len(keys) != 2 {
		t.Fatalf("model calls = %d, want 2", len(keys))
	}
	for i, k := range keys {
		if k != testTenantKey {
			t.Errorf("model call %d used %q, want the tenant's key", i+1, k)
		}
	}
	noUnstamped()
}

func TestCron_FanOutIsOneRunPerSubjectAndOneFailureStaysItsOwn(t *testing.T) {
	w := newWorld(t)
	noStartDelay(t)
	ben := w.person("Ben Bartender", roleMarketing)
	a := w.agent("Helper")
	rec := w.people("test_people", w.maya, w.omar, ben)
	rec.prepare = func(r agenthooks.Run) (agenthooks.Prepared, error) {
		switch r.Subject {
		case w.omar.UserID:
			return agenthooks.Prepared{}, errors.New("mailbox unreachable")
		case ben.UserID:
			return agenthooks.Prepared{Skip: "Nothing new."}, nil
		}
		return agenthooks.Prepared{Brief: "BRIEF-FOR-MAYA"}, nil
	}
	s := w.schedule(a.Name, "Look after each person.", "test_people")
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Looked after Maya.", "outcome": OutcomeDone}))
	w.fire(s)

	runs := w.runs()
	if len(runs) != 3 {
		t.Fatalf("runs = %d, want exactly one per subject (3)", len(runs))
	}
	by := map[uuid.UUID]Run{}
	for _, r := range runs {
		if r.OnBehalfOf == nil || r.Trigger != TriggerCron {
			t.Fatalf("run %+v: want a cron run with a subject", r)
		}
		by[*r.OnBehalfOf] = r
	}
	if len(by) != 3 {
		t.Fatalf("subjects = %d, want 3 distinct", len(by))
	}
	if r := by[w.maya.UserID]; r.Status != StatusCompleted || r.Summary != "Looked after Maya." {
		t.Errorf("Maya's run: %q %q", r.Status, r.Summary)
	}
	if r := by[w.omar.UserID]; r.Status != StatusFailed || !strings.Contains(r.Error, "mailbox unreachable") {
		t.Errorf("Omar's run: %q %q, want failed with the reason", r.Status, r.Error)
	}
	if r := by[ben.UserID]; r.Status != StatusCompleted || r.Summary != "Nothing new." || r.SessionID != nil {
		t.Errorf("Ben's run: %q %q session %v, want completed with no model call", r.Status, r.Summary, r.SessionID)
	}
	calls := w.llm.calls()
	if len(calls) != 1 {
		t.Fatalf("model calls = %d, want 1 (only Maya's run had work)", len(calls))
	}
	text := requestText(t, calls[0])
	if !strings.Contains(text, "BRIEF-FOR-MAYA") || !strings.Contains(text, "Maya Marketing") {
		t.Error("Maya's run should be told who it is for and given what was gathered")
	}
	if done, told := rec.finished[w.maya.UserID]; !told || !done {
		t.Errorf("the subject set should be told Maya's run completed (told %v, completed %v)", told, done)
	}
}

func TestCron_ALiveRunIsNotDoubledAndASecondScheduleIsRefused(t *testing.T) {
	w := newWorld(t)
	noStartDelay(t)
	a := w.agent("Helper")
	w.people("test_people", w.maya)
	s := w.schedule(a.Name, "Look after each person.", "test_people")
	job := w.job(s.ID)
	for range 2 { // two fires before any run starts
		if _, err := w.svc.fire(w.ctx, job); err != nil {
			t.Fatalf("fire: %v", err)
		}
	}
	if n := len(w.runs()); n != 1 {
		t.Fatalf("runs = %d, want 1: the first is still queued", n)
	}
	other := w.agent("Second Helper")
	if _, err := w.svc.CreateSchedule(w.ctx, w.admin, ScheduleInput{
		Agent: other.Name, CronExpr: "0 9 * * *", Instructions: "Same people.", Subjects: "test_people",
	}); err == nil || !strings.Contains(err.Error(), "already has a schedule") {
		t.Errorf("a second schedule over the same people: err = %v, want refused", err)
	}
	if _, err := w.svc.CreateSchedule(w.ctx, w.admin, ScheduleInput{
		Agent: a.Name, CronExpr: "0 9 * * *", Instructions: "x", Subjects: "nobody_at_all",
	}); err == nil {
		t.Error("a schedule over an unknown group should be refused")
	}
}

func TestCron_BudgetTurnLimitAndDisabledAgentGuardScheduledRuns(t *testing.T) {
	w := newWorld(t)
	noStartDelay(t)
	a := w.agent("Reporter")
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{MaxTurnsPerRun: ptr(1), DailyBudgetUSD: ptr(0.01)}); err != nil {
		t.Fatalf("setting limits: %v", err)
	}
	s := w.schedule(a.Name, "Write the report.", "")

	// One turn allowed: the run is stopped at its limit, summary on the run.
	spendy := callTool("get_memory", map[string]any{"name": "nothing"})
	spendy.Usage = anthropic.Usage{InputTokens: 100_000, OutputTokens: 10_000}
	w.llm.script(spendy, say("Got as far as opening my notes."))
	w.fire(s)
	first := w.onlyRun()
	if first.Status != StatusStoppedLimit || !strings.Contains(first.Summary, "opening my notes") {
		t.Fatalf("first run: %q %q, want stopped_limit with its own summary", first.Status, first.Summary)
	}

	// It is now over its daily budget: the next fire is recorded as
	// skipped once, and the fire after that adds nothing.
	before := len(w.llm.calls())
	w.fire(s)
	w.fire(s)
	runs := w.runs()
	if len(runs) != 2 || runs[1].Status != StatusSkippedBudget || !strings.Contains(runs[1].Summary, "daily budget") {
		t.Fatalf("runs = %d, last %q %q; want one skipped_budget row for the day", len(runs), runs[len(runs)-1].Status, runs[len(runs)-1].Summary)
	}
	if len(w.llm.calls()) != before {
		t.Error("a run refused for budget must not call the model")
	}

	// Disabled: nothing is queued at all, and the schedule keeps its place.
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{Enabled: ptr(false), DailyBudgetUSD: ptr(50.0)}); err != nil {
		t.Fatalf("disabling: %v", err)
	}
	w.fire(s)
	if n := len(w.runs()); n != 2 {
		t.Errorf("runs = %d after firing a disabled agent's schedule, want 2", n)
	}
	if j := w.job(s.ID); j.Status != models.JobStatusActive {
		t.Errorf("schedule status %q, want active", j.Status)
	}
}

func TestCron_StartDelayPauseResumeAndDelete(t *testing.T) {
	w := newWorld(t)
	old := startDelay
	startDelay = func() time.Duration { return 2 * time.Minute }
	t.Cleanup(func() { startDelay = old })
	a := w.agent("Reporter")
	s := w.schedule(a.Name, "Write the report.", "")
	w.fire(s)
	run := w.onlyRun()
	if run.Status != StatusQueued {
		t.Fatalf("run status %q, want queued: its start is delayed", run.Status)
	}
	if due := w.job(*run.JobID).NextRunAt; time.Until(due) < time.Minute || time.Until(due) > 3*time.Minute {
		t.Errorf("run due in %v, want about two minutes", time.Until(due))
	}
	if d := old(); d < 0 || d >= maxStartDelay {
		t.Errorf("default start delay %v, want within [0, %v)", d, maxStartDelay)
	}

	// Paused: a due schedule does not fire.
	out := w.mustMCP(w.admin, toolUpdateSchedule, map[string]any{"schedule_id": s.ID.String(), "paused": true})
	if !strings.Contains(out, "PAUSED") {
		t.Errorf("update reply should show it paused: %s", out)
	}
	w.makeDue(s.ID, time.Hour)
	w.runDue()
	if n := len(w.runs()); n != 1 {
		t.Fatalf("runs = %d, want 1: a paused schedule must not fire", n)
	}
	// Resumed: next fire from now, the missed one is not made up.
	w.mustMCP(w.admin, toolUpdateSchedule, map[string]any{"schedule_id": s.ID.String(), "paused": false})
	if j := w.job(s.ID); j.Status != models.JobStatusActive || !j.NextRunAt.After(time.Now()) {
		t.Errorf("resumed schedule: status %q next %v, want active and in the future", j.Status, j.NextRunAt)
	}
	w.mustMCP(w.admin, toolUpdateSchedule, map[string]any{"schedule_id": s.ID.String(), "delete": true})
	if j, _ := models.GetJob(w.ctx, w.pool, w.tenant.ID, s.ID); j != nil {
		t.Error("the schedule should be gone")
	}
	if n := len(w.runs()); n != 1 {
		t.Errorf("runs = %d, want the past run kept", n)
	}
}

func TestCron_ScheduleToolsOnBothSurfaces(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Reporter")
	w.people("test_people", w.maya)
	out := w.mustMCP(w.admin, toolScheduleAgent, map[string]any{
		"agent": a.Name, "cron_expr": "30 7 * * 1-5", "instructions": "Write the report.", "name": "Morning report",
	})
	if !strings.Contains(out, "Morning report") || !strings.Contains(out, "30 7 * * 1-5") {
		t.Errorf("schedule_agent reply: %s", out)
	}
	// The same tool in Kit's own loop.
	out, err := w.loopTool(w.admin, toolScheduleAgent, map[string]any{
		"agent": a.Name, "cron_expr": "0 12 * * *", "instructions": "Check in on people.", "subjects": "test_people",
	})
	if err != nil || !strings.Contains(out, "one run per person in: test_people") {
		t.Errorf("schedule_agent in the loop: %q, %v", out, err)
	}
	list := w.mustMCP(w.admin, toolListSchedules, map[string]any{})
	loopList, err := w.loopTool(w.admin, toolListSchedules, map[string]any{})
	if err != nil || list != loopList {
		t.Errorf("list_agent_schedules differs between surfaces (err %v):\n%s\n---\n%s", err, list, loopList)
	}
	if !strings.Contains(list, "Morning report") || !strings.Contains(list, "test_people: test people") {
		t.Errorf("list should show both schedules and the groups: %s", list)
	}
	if got := w.mustMCP(w.admin, "get_agent", map[string]any{"agent": a.Name}); !strings.Contains(got, "Schedules:") {
		t.Errorf("get_agent should show the agent's schedules: %s", got)
	}
	// The generic job listing shows them too, for an admin.
	jobs, err := services.NewJobService(w.pool).List(w.ctx, w.admin, false)
	if err != nil || !strings.Contains(services.FormatJobList(jobs, time.UTC), "Morning report") {
		t.Errorf("list_jobs should include an agent's schedule (err %v)", err)
	}
	for _, name := range []string{toolScheduleAgent, toolListSchedules, toolUpdateSchedule} {
		if out, isErr := w.mcp(w.maya, name, map[string]any{"agent": a.Name, "cron_expr": "0 9 * * *", "instructions": "x", "schedule_id": uuid.NewString()}); !isErr {
			t.Errorf("%s as a non-admin should be refused, got: %s", name, out)
		}
	}
	if _, isErr := w.mcp(w.admin, toolScheduleAgent, map[string]any{"agent": a.Name, "cron_expr": "whenever", "instructions": "x"}); !isErr {
		t.Error("a bad cron expression should be refused")
	}
	// Deleting the agent takes its schedules with it.
	if _, err := w.svc.Delete(w.ctx, w.admin, a.Name); err != nil {
		t.Fatalf("deleting agent: %v", err)
	}
	if left, _ := models.ListAgentCronJobs(w.ctx, w.pool, w.tenant.ID, nil); len(left) != 0 {
		t.Errorf("schedules left after deleting the agent: %d", len(left))
	}
}

func TestCron_ARunAboutOnePersonKeepsToThatPerson(t *testing.T) {
	w := newWorld(t)
	noStartDelay(t)
	a := w.agent("Helper", "create_briefing", "post_to_channel")
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{HomeChannel: ptr("C0HOME")}); err != nil {
		t.Fatalf("setting home channel: %v", err)
	}
	w.people("test_people", w.omar)
	s := w.schedule(a.Name, "Look after each person.", "test_people")
	w.llm.script(
		callTool("create_briefing", map[string]any{"title": "For Omar only", "body": "PRIVATE-TO-OMAR", "role_scopes": []any{roleMarketing}}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Briefed.", "outcome": OutcomeDone}),
	)
	w.fire(s)
	if r := w.onlyRun(); r.Status != StatusCompleted {
		t.Fatalf("run %q error %q", r.Status, r.Error)
	}
	offered := toolsOffered(w.llm.calls()[0])
	for _, banned := range []string{"post_to_channel", toolReplyInThread} {
		if slices.Contains(offered, banned) {
			t.Errorf("a run about one person was offered %s", banned)
		}
	}
	// The card went to Omar alone, whatever role the model named.
	var his, others int
	err := w.pool.QueryRow(w.ctx, `
		SELECT count(*) FILTER (WHERE s.user_id = $2), count(*) FILTER (WHERE s.user_id IS DISTINCT FROM $2)
		FROM app_cards c
		JOIN app_card_scopes cs ON cs.card_id = c.id AND cs.tenant_id = c.tenant_id
		JOIN scopes s ON s.id = cs.scope_id AND s.tenant_id = cs.tenant_id
		WHERE c.tenant_id = $1 AND c.title = 'For Omar only'`, w.tenant.ID, w.omar.UserID).Scan(&his, &others)
	if err != nil || his != 1 || others != 0 {
		t.Errorf("card scopes: %d to Omar, %d to anyone else (err %v); want 1 and 0", his, others, err)
	}
}
