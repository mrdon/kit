package agents

import (
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/tools"
)

// settleWorld is a world with one agent, a fake kind and a binding whose
// poll opens a single task, which has been polled once.
func settleWorld(t *testing.T, grants ...string) (*world, *AgentDetail, *fakeKind, *task.Task) {
	t.Helper()
	w := newWorld(t)
	a := w.agent("Helper", grants...)
	f := registerFake(t, nil)
	f.onPoll = opensOne("settle:")
	w.bind(f.name, a.Name)
	if err := w.poll(f.name); err != nil {
		t.Fatalf("poll: %v", err)
	}
	runs := w.runs()
	if len(runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(runs))
	}
	tk, _ := w.taskNow(*runs[0].TaskID)
	return w, a, f, tk
}

func wantOutcomes(t *testing.T, f *fakeKind, want ...agenthooks.Outcome) {
	t.Helper()
	got := f.outcomes()
	if len(got) != len(want) {
		t.Fatalf("Settled called with %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Settled called with %v, want %v", got, want)
		}
	}
}

func TestSettled_Finished(t *testing.T) {
	w, _, f, tk := settleWorld(t)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}))
	w.runDue()
	wantOutcomes(t, f, agenthooks.OutcomeCompleted)
	if s := f.settled[0]; s.Task.ID != tk.ID || s.Binding.Kind != f.name {
		t.Errorf("Settled got task %s binding kind %q", s.Task.ID, s.Binding.Kind)
	}
}

func TestSettled_StoppedWithoutFinishing(t *testing.T) {
	w, _, f, _ := settleWorld(t)
	w.llm.script(say("I think that is it."))
	w.runDue()
	wantOutcomes(t, f, agenthooks.OutcomeFailed)
}

func TestSettled_TurnLimit(t *testing.T) {
	w, a, f, tk := settleWorld(t, "add_task_comment")
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{MaxTurnsPerRun: ptr(1)}); err != nil {
		t.Fatalf("setting limit: %v", err)
	}
	w.llm.script(
		callTool("add_task_comment", map[string]any{"task_id": tk.ID.String(), "content": "one"}),
		say("Left: the rest."),
	)
	w.runDue()
	wantOutcomes(t, f, agenthooks.OutcomeLimit)
}

func TestSettled_ModelAPIFailureIsNotTheWorksFault(t *testing.T) {
	w, _, f, _ := settleWorld(t)
	w.llm.refuse = func(anthropic.Request) (int, string) { return 500, "" }
	w.runDue()
	got := f.outcomes()
	if len(got) != 1 || got[0] != agenthooks.OutcomeInfra {
		t.Errorf("Settled got %v after the API failed, want infra", got)
	}
}

func TestSettled_BudgetSkippedAtQueueTime(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{DailyBudgetUSD: ptr(0.0)}); err != nil {
		t.Fatalf("budget: %v", err)
	}
	f := registerFake(t, nil)
	f.onPoll = opensOne("budget:")
	w.bind(f.name, a.Name)
	_ = w.poll(f.name)
	if r := w.onlyRun(); r.Status != StatusSkippedBudget {
		t.Fatalf("run = %s, want skipped_budget", r.Status)
	}
	wantOutcomes(t, f, agenthooks.OutcomeInfra)
}

func TestSettled_BudgetSpentBeforeItStarts(t *testing.T) {
	w, a, f, _ := settleWorld(t)
	if _, err := w.pool.Exec(w.ctx, `
		UPDATE agent_profiles SET daily_budget_usd = 0 WHERE tenant_id = $1 AND user_id = $2`,
		w.tenant.ID, a.UserID); err != nil {
		t.Fatalf("budget: %v", err)
	}
	w.runDue()
	if r := w.onlyRun(); r.Status != StatusSkippedBudget {
		t.Fatalf("run = %s, want skipped_budget at start", r.Status)
	}
	wantOutcomes(t, f, agenthooks.OutcomeInfra)
}

func TestSettled_RunRecoveredAsInterrupted(t *testing.T) {
	w, _, f, _ := settleWorld(t)
	run := w.onlyRun()
	if _, err := w.pool.Exec(w.ctx, `
		UPDATE agent_runs SET status = 'running', started_at = now() - interval '2 hours',
			created_at = now() - interval '2 hours' WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, run.ID); err != nil {
		t.Fatalf("ageing the run: %v", err)
	}
	if n, err := w.svc.FailStuckRuns(w.ctx, w.tenant.ID, StuckRunAfter); err != nil || n != 1 {
		t.Fatalf("FailStuckRuns = %d, %v", n, err)
	}
	wantOutcomes(t, f, agenthooks.OutcomeInfra) // being cut off says nothing about the work
}

func TestSettled_NotCalledForOtherTasksOrADeletedBinding(t *testing.T) {
	w, a, f, _ := settleWorld(t)
	// A person's own task for the same agent is nobody's trigger.
	plain := w.assign("Ordinary task", a.UserID)
	w.llm.script(
		callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}),
	)
	w.runDue()
	w.runDue()
	if got := f.outcomes(); len(got) != 1 {
		t.Errorf("Settled called %d times for one binding task and one plain task (%s)", len(got), plain.Title)
	}
	// Once the binding is gone nothing is called, and nothing breaks.
	bs, _ := listBindings(w.ctx, w.pool, w.tenant.ID, f.name, nil, false)
	if err := w.svc.DeleteBinding(w.ctx, w.admin, bs[0].ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	w.svc.settleRun(w.ctx, w.tenant.ID, w.runs()[0].ID, StatusCompleted)
	if got := f.outcomes(); len(got) != 1 {
		t.Errorf("Settled called for a deleted binding: %v", got)
	}
}

// -- the two tool surfaces ------------------------------------------------

func TestTriggerTools_BothSurfacesAndAgreeing(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.Personal = true })

	adminDefs := tools.NewRegistry(w.ctx, w.admin, false).Policies()
	mcpNames := map[string]bool{}
	for _, tool := range instance.RegisterMCPTools(w.pool, nil) {
		mcpNames[tool.Tool.Name] = true
	}
	for _, name := range triggerToolNames {
		if _, ok := adminDefs[name]; !ok {
			t.Errorf("%s is missing from the agent-loop surface", name)
		}
		if !mcpNames[name] {
			t.Errorf("%s is missing from the MCP surface", name)
		}
	}
	// An agent gets none of them, on either surface.
	agentCaller := w.callerFor(a.UserID)
	agentDefs := tools.NewRegistry(w.ctx, agentCaller, false).Policies()
	for _, name := range triggerToolNames {
		if _, ok := agentDefs[name]; ok {
			t.Errorf("the agent registry offers %s", name)
		}
		if _, isErr := w.mcp(agentCaller, name, map[string]any{"binding_id": a.UserID.String()}); !isErr {
			t.Errorf("%s over MCP for an agent should be refused", name)
		}
	}

	// The same text from each surface.
	kindsLoop, err := w.loopTool(w.admin, toolListTriggerKinds, nil)
	if err != nil {
		t.Fatalf("list_trigger_kinds in the loop: %v", err)
	}
	if kindsMCP := w.mustMCP(w.admin, toolListTriggerKinds, nil); kindsMCP != kindsLoop || !strings.Contains(kindsLoop, f.name) {
		t.Errorf("list_trigger_kinds differs by surface:\nloop: %s\nmcp:  %s", kindsLoop, kindsMCP)
	}
	args := map[string]any{"kind": f.name, "agent": a.Name, "role": roleMarketing, "settings": map[string]any{"mailbox": "inbox"}}
	created, err := w.loopTool(w.admin, toolCreateBinding, args)
	if err != nil || !strings.Contains(created, "binding_id:") {
		t.Fatalf("create_trigger_binding in the loop: %q %v", created, err)
	}
	if viaMCP := w.mustMCP(w.admin, toolCreateBinding, args); !strings.Contains(viaMCP, `"mailbox": "inbox"`) {
		t.Errorf("create over MCP lost the settings: %s", viaMCP)
	}
	listLoop, err := w.loopTool(w.admin, toolListBindings, nil)
	if err != nil {
		t.Fatalf("list in the loop: %v", err)
	}
	if listMCP := w.mustMCP(w.admin, toolListBindings, nil); listMCP != listLoop {
		t.Errorf("list_trigger_bindings differs by surface:\nloop: %s\nmcp:  %s", listLoop, listMCP)
	}
	// Both refuse the same people for the same reason.
	_, loopErr := w.loopTool(w.omar, toolCreateBinding, args)
	mcpText, isErr := w.mcp(w.omar, toolCreateBinding, args)
	if loopErr == nil || !isErr || loopErr.Error() != mcpText {
		t.Errorf("refusal differs: loop %v, mcp %q", loopErr, mcpText)
	}
}
