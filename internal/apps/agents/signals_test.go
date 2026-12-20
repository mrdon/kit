package agents

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/services"
)

// age moves everything the tenant's runs have written an hour into the
// past, so what a person does next is plainly after the run and not part
// of its own finish.
func (w *world) age() {
	w.t.Helper()
	for _, q := range []string{
		`UPDATE agent_runs SET created_at = created_at - interval '1 hour', started_at = started_at - interval '1 hour',
			finished_at = finished_at - interval '1 hour' WHERE tenant_id = $1`,
		`UPDATE app_task_events SET created_at = created_at - interval '1 hour' WHERE tenant_id = $1`,
		`UPDATE agent_config_versions SET created_at = created_at - interval '1 hour' WHERE tenant_id = $1`,
	} {
		if _, err := w.pool.Exec(w.ctx, q, w.tenant.ID); err != nil {
			w.t.Fatalf("ageing: %v", err)
		}
	}
}

func (w *world) signalsOf(runID uuid.UUID) map[string]RunSignal {
	w.t.Helper()
	list, err := w.svc.RunSignals(w.ctx, w.admin, runID)
	if err != nil {
		w.t.Fatalf("run signals: %v", err)
	}
	out := map[string]RunSignal{}
	for _, g := range list {
		out[g.Kind] = g
	}
	return out
}

func kinds(m map[string]RunSignal) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A scripted week: each run does one thing, and the signals say exactly
// that, run by run and in the totals.
func TestSignals_MatchWhatTheRunsDid(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "add_task_comment", "post_to_channel", "create_decision")
	cardSvc := cards.ServiceForGating()
	tasks := task.Service()
	runOn := map[string]uuid.UUID{}
	latestRun := func(name string) {
		runs := w.runs()
		runOn[name] = runs[len(runs)-1].ID
	}

	// 1. Finishes; later a person reopens the task, then cancels it with a reason.
	done := w.assign("Write the trivia post", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Posted.", "outcome": OutcomeDone}))
	w.runDue()
	latestRun("done")

	// 2. A tool call fails twice, then it blocks the task.
	blocked := w.assign("Write the quiz post", a.UserID)
	// A tool it was never granted is refused each time it tries.
	w.llm.script(
		callTool("list_tasks", map[string]any{}),
		callTool("list_tasks", map[string]any{}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Which date?", "outcome": OutcomeBlocked}),
	)
	w.runDue()
	latestRun("blocked")
	_ = blocked

	// 3. An approval card, declined.
	w.assign("Announce the quiz", a.UserID)
	w.llm.script(callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Quiz!"}))
	w.runDue()
	latestRun("declined")
	if _, err := cardSvc.ResolveDecision(w.ctx, w.maya, w.pendingCards()[0].ID, "skip", noDM{}); err != nil {
		t.Fatalf("declining: %v", err)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Not posted.", "outcome": OutcomeDone}))
	w.runDue()

	// 4. An approval card, approved.
	w.assign("Announce trivia", a.UserID)
	w.llm.script(callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Trivia!"}))
	w.runDue()
	latestRun("approved")
	if _, err := cardSvc.ResolveDecision(w.ctx, w.maya, w.pendingCards()[0].ID, "approve", noDM{}); err != nil {
		t.Fatalf("approving: %v", err)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Posted.", "outcome": OutcomeDone}))
	w.runDue()

	// 5. A draft on a card, which a person rewrites before approving.
	w.assign("Draft the newsletter", a.UserID)
	w.llm.script(
		callTool("create_decision", map[string]any{
			"title": "Newsletter draft", "context": "Hello all",
			"options": []any{
				map[string]any{"option_id": "approve", "label": "Send it", "prompt": "send the newsletter"},
				map[string]any{"option_id": "decline", "label": "Bin it", "sort_order": 1},
			},
		}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Drafted; waiting on a decision.", "outcome": OutcomeBlocked}),
	)
	w.runDue()
	latestRun("draft")
	draft := w.pendingCards()[0]
	better := "send the newsletter, but fix the date first"
	if _, err := cardSvc.ReviseDecisionOption(w.ctx, w.maya, draft.ID, "approve", nil, &better); err != nil {
		t.Fatalf("revising: %v", err)
	}
	if _, err := cardSvc.ResolveDecision(w.ctx, w.maya, draft.ID, "approve", noDM{}); err != nil {
		t.Fatalf("approving the draft: %v", err)
	}
	// The answer wakes the agent on the task, and it finishes it.
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Sent.", "outcome": OutcomeDone}))
	w.runDue()
	before := len(w.runs())

	// 6. Stops at its turn limit.
	w.mustMCP(w.admin, "update_agent", map[string]any{"agent": a.Name, "max_turns_per_run": float64(2)})
	limitTask := w.assign("Write the long read", a.UserID)
	w.llm.script(
		callTool("add_task_comment", map[string]any{"task_id": limitTask.ID.String(), "content": "Starting."}),
		callTool("add_task_comment", map[string]any{"task_id": limitTask.ID.String(), "content": "Still going."}),
		say("Started; the rest is still to write."),
	)
	w.runDue()
	runs := w.runs()
	if len(runs) <= before {
		t.Fatalf("the turn-limit run did not happen: %d runs", len(runs))
	}
	for i := range runs {
		if runs[i].TaskID != nil && *runs[i].TaskID == limitTask.ID {
			runOn["limit"] = runs[i].ID
			if runs[i].Status != StatusStoppedLimit {
				t.Fatalf("limit run = %s (%s)", runs[i].Status, runs[i].Error)
			}
		}
	}

	// Later, a person reopens the first task and then cancels it.
	w.age()
	todo := "open"
	if _, err := tasks.Update(w.ctx, w.maya, done.ID, task.UpdateInput{Status: &todo, ClearAssignee: true}); err != nil {
		t.Fatalf("reopening: %v", err)
	}
	if _, err := tasks.Cancel(w.ctx, w.maya, done.ID, "we cancelled trivia night"); err != nil {
		t.Fatalf("cancelling: %v", err)
	}

	want := map[string][]string{
		"done":     {services.SignalRunCompleted, services.SignalTaskReopened, services.SignalTaskTakenBack, services.SignalTaskCancelled},
		"blocked":  {services.SignalRunCompleted, services.SignalRunBlocked, services.SignalToolErrors},
		"declined": {services.SignalRunCompleted, services.SignalGateDeclined},
		"approved": {services.SignalRunCompleted, services.SignalGateApproved},
		"draft":    {services.SignalRunCompleted, services.SignalRunBlocked, services.SignalDraftApproved, services.SignalCardEdited},
		"limit":    {services.SignalTurnLimit},
	}
	for name, kindsWanted := range want {
		got := w.signalsOf(runOn[name])
		if len(got) != len(kindsWanted) {
			t.Errorf("%s run: signals %v, want %v", name, kinds(got), kindsWanted)
		}
		for _, k := range kindsWanted {
			if _, ok := got[k]; !ok {
				t.Errorf("%s run: no %s signal (have %v)", name, k, kinds(got))
			}
		}
	}
	if g := w.signalsOf(runOn["blocked"])[services.SignalToolErrors]; g.Quantity != 2 || g.Detail != "list_tasks ×2" {
		t.Errorf("tool errors = %+v, want 2 on list_tasks and nothing the tool said", g)
	}
	if g := w.signalsOf(runOn["done"])[services.SignalTaskCancelled]; !strings.Contains(g.Detail, "we cancelled trivia night") {
		t.Errorf("a cancelled task should carry the reason given: %+v", g)
	}

	// The totals, and the split by version: the turn limit came in with
	// the last edit, so the limit run is the only one under it.
	reports, err := w.svc.SignalReports(w.ctx, w.admin, a.Name, 7)
	if err != nil {
		t.Fatal(err)
	}
	r := reports[0]
	wantCounts := map[string]int{
		services.SignalRunCompleted: 6, services.SignalRunBlocked: 2, services.SignalTurnLimit: 1, services.SignalToolErrors: 2,
		services.SignalGateApproved: 1, services.SignalGateDeclined: 1, services.SignalDraftApproved: 1, services.SignalCardEdited: 1,
		services.SignalTaskCancelled: 1, services.SignalTaskReopened: 1, services.SignalTaskTakenBack: 1,
	}
	if r.Runs != 7 || r.SubjectRuns != 0 || len(r.Signals) != len(wantCounts) {
		t.Errorf("report: %d runs, signals %v, want 7 runs and %v", r.Runs, r.Signals, wantCounts)
	}
	for k, n := range wantCounts {
		if r.Signals[k] != n {
			t.Errorf("%s = %d, want %d", k, r.Signals[k], n)
		}
	}
	if rate, answered, ok := r.RejectionRate(); !ok || answered != 3 || rate < 0.33 || rate > 0.34 {
		t.Errorf("rejection rate = %v of %d (%v), want a third of 3", rate, answered, ok)
	}
	latest := w.latest(a.UserID).Version
	var underLatest, earlier int
	for _, v := range r.ByVersion {
		if v.Version == latest {
			underLatest = v.Runs
		} else {
			earlier += v.Runs
		}
	}
	if underLatest != 1 || earlier != 6 {
		t.Errorf("runs by version = %+v, want 1 under v%d and 6 before", r.ByVersion, latest)
	}

	// Collecting again changes nothing.
	if err := w.svc.CollectSignals(w.ctx, w.tenant.ID); err != nil {
		t.Fatal(err)
	}
	again, _ := w.svc.SignalReports(w.ctx, w.admin, a.Name, 7)
	for k, n := range wantCounts {
		if again[0].Signals[k] != n {
			t.Errorf("after collecting twice, %s = %d, want %d", k, again[0].Signals[k], n)
		}
	}
	out := w.mustMCP(w.admin, toolSignals, map[string]any{"agent": a.Name})
	if !strings.Contains(out, "we cancelled trivia night") || !strings.Contains(out, "Rejection rate: 33%") {
		t.Errorf("get_agent_signals: %s", out)
	}
	if loop, err := w.loopTool(w.admin, toolSignals, map[string]any{"agent": a.Name}); err != nil || loop != out {
		t.Errorf("the loop and MCP should render signals the same: %v\n%s", err, loop)
	}
}

// A run about one person is counted, and nothing it read or wrote is
// kept with its signals.
func TestSignals_ASubjectRunIsCountedAndNothingElse(t *testing.T) {
	w := newWorld(t)
	noStartDelay(t)
	a := w.agent("Helper", "add_task_comment")
	w.people("test_people", w.omar)
	s := w.schedule(a.Name, "Look after each person.", "test_people")
	w.llm.script(
		callTool("list_tasks", map[string]any{"search": "OMARS-SECRET"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "OMARS-SUMMARY", "outcome": OutcomeDone}),
	)
	w.fire(s)
	run := w.onlyRun()
	got := w.signalsOf(run.ID)
	if _, ok := got[services.SignalRunCompleted]; !ok || got[services.SignalToolErrors].Quantity != 1 || got[services.SignalToolErrors].Detail != "" {
		t.Fatalf("signals of the subject run: %+v", got)
	}
	reports, err := w.svc.SignalReports(w.ctx, w.admin, a.Name, 7)
	if err != nil {
		t.Fatal(err)
	}
	if r := reports[0]; r.Runs != 1 || r.SubjectRuns != 1 || len(r.Notes) != 0 {
		t.Errorf("report = %+v, want one subject run and no notes", r)
	}
	var leaked int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*) FROM agent_signals WHERE tenant_id = $1 AND detail LIKE '%OMARS%'`,
		w.tenant.ID).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("%d signals carry the subject run's content (%v)", leaked, err)
	}
	if out := w.mustMCP(w.admin, toolSignals, map[string]any{}); strings.Contains(out, "OMARS") || !strings.Contains(out, "about one person") {
		t.Errorf("get_agent_signals on a subject run: %s", out)
	}
}
