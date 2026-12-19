package agents

// The two acceptance tests for phase P1 of docs/agent-swarm.md.

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/cards"
)

// offered returns the names of the client tools a model request carried.
func offered(req anthropic.Request) []string {
	var names []string
	for _, tl := range req.Tools {
		if tl.Type == "" {
			names = append(names, tl.Name)
		}
	}
	slices.Sort(names)
	return names
}

// requestText flattens everything a model request said, for assertions on
// what the model was shown.
func requestText(t *testing.T, req anthropic.Request) string {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("encoding request: %v", err)
	}
	return string(b)
}

// An admin creates an agent over MCP and gives it a role and a tool. A
// teammate assigns it a task. The run comments on the task and completes
// it, without anyone being asked for approval.
func TestAcceptance_AgentCreatedOverMCPCommentsOnAndCompletesItsTask(t *testing.T) {
	w := newWorld(t)

	out := w.mustMCP(w.admin, "create_agent", map[string]any{
		"name":        "Promo Writer",
		"description": "Write short promo copy for upcoming events.",
	})
	if !strings.Contains(out, "Promo Writer") {
		t.Fatalf("create_agent reply should name the agent, got: %s", out)
	}
	w.mustMCP(w.admin, "set_agent_roles", map[string]any{"agent": "Promo Writer", "roles": []any{roleMarketing}})
	w.mustMCP(w.admin, "grant_agent_tool", map[string]any{"agent": "Promo Writer", "tool": "add_task_comment"})

	promo, err := w.svc.Get(w.ctx, w.admin, "Promo Writer")
	if err != nil {
		t.Fatalf("loading agent: %v", err)
	}
	tk := w.assign("Write a post for trivia night", promo.UserID)

	queued := w.onlyRun()
	if queued.Status != StatusQueued || queued.Trigger != TriggerTask {
		t.Fatalf("assigning should queue a task-triggered run, got status=%s trigger=%s", queued.Status, queued.Trigger)
	}
	if queued.RequestedBy == nil || *queued.RequestedBy != w.maya.UserID {
		t.Errorf("run should record who asked: got %v, want %s", queued.RequestedBy, w.maya.UserID)
	}

	w.llm.script(
		callTool("add_task_comment", map[string]any{"task_id": tk.ID.String(), "content": "Draft: Trivia night, Thursday at 7."}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Drafted the post; it is in the comment above.", "outcome": OutcomeDone}),
	)
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusCompleted {
		t.Fatalf("run status = %s (error %q), want completed", run.Status, run.Error)
	}
	if run.Summary != "Drafted the post; it is in the comment above." {
		t.Errorf("run summary = %q", run.Summary)
	}
	if run.SessionID == nil || run.FinishedAt == nil || run.StartedAt == nil {
		t.Errorf("run should record its session and times: %+v", run)
	}
	if run.InputTokens != 2000 || run.OutputTokens != 200 || run.CostUSD <= 0 {
		t.Errorf("run should tally two model calls of usage and a cost: in=%d out=%d cost=%f",
			run.InputTokens, run.OutputTokens, run.CostUSD)
	}

	got, events := w.taskNow(tk.ID)
	if got.Status != "done" {
		t.Errorf("task status = %s, want done", got.Status)
	}
	wantComments := []string{"Draft: Trivia night, Thursday at 7.", "Drafted the post; it is in the comment above."}
	if c := commentsBy(events, promo.UserID); !slices.Equal(c, wantComments) {
		t.Errorf("agent comments = %q, want %q", c, wantComments)
	}

	calls := w.llm.calls()
	if len(calls) != 2 {
		t.Fatalf("model calls = %d, want 2 (finish_task_run must end the run)", len(calls))
	}
	wantTools := []string{"add_task_comment", toolFinishTaskRun, "load_skill", "load_skill_file", "resolve_decision", "revise_decision_option"}
	slices.Sort(wantTools)
	if got := offered(calls[0]); !slices.Equal(got, wantTools) {
		t.Errorf("tools offered = %v, want exactly %v", got, wantTools)
	}
	first := requestText(t, calls[0])
	for _, want := range []string{"You are Promo Writer", "Write short promo copy for upcoming events.", "Write a post for trivia night", tk.ID.String()} {
		if !strings.Contains(first, want) {
			t.Errorf("first model request should contain %q", want)
		}
	}
	if cards := w.pendingCards(); len(cards) != 0 {
		t.Errorf("an internal tool must not file a card, got %d", len(cards))
	}
	if len(w.slack.Captured) != 0 {
		t.Errorf("nothing should have been posted to Slack, got %+v", w.slack.Captured)
	}
}

// A granted tool that leaves Kit files an approval card scoped to the
// task's role and the run stops as waiting_decision. Approving runs the
// call and resumes the run in the same session, and it finishes.
func TestAcceptance_ExternalToolWaitsForApprovalThenResumesAndFinishes(t *testing.T) {
	w := newWorld(t)
	promo := w.agent("Promo Poster", "post_to_channel")
	tk := w.assign("Announce trivia night", promo.UserID)

	post := map[string]any{"channel": "C0PROMO", "text": "Trivia night is Thursday at 7!"}
	w.llm.script(callTool("post_to_channel", post))
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusWaitingDecision || run.WaitingSince == nil {
		t.Fatalf("run status = %s (error %q), want waiting_decision with waiting_since set", run.Status, run.Error)
	}
	if n := len(w.llm.calls()); n != 1 {
		t.Fatalf("model calls = %d, want 1: the run must stop at the gate, not carry on", n)
	}
	if len(w.slack.Captured) != 0 {
		t.Fatalf("the post must not go out before approval, got %+v", w.slack.Captured)
	}
	pending := w.pendingCards()
	if len(pending) != 1 {
		t.Fatalf("pending cards = %d, want 1", len(pending))
	}
	card := pending[0]
	if !slices.Equal(card.Roles, []string{roleMarketing}) {
		t.Errorf("card role scopes = %v, want [%s]: it must go to the task's team only", card.Roles, roleMarketing)
	}
	if card.JobID == nil || run.JobID == nil || *card.JobID != *run.JobID {
		t.Errorf("card origin job = %v, want the run's job %v", card.JobID, run.JobID)
	}
	if card.SessionID == nil || *card.SessionID != *run.SessionID {
		t.Errorf("card origin session = %v, want the run's session %v", card.SessionID, run.SessionID)
	}
	if got, _ := w.taskNow(tk.ID); got.Status == "done" || got.Status == "blocked" {
		t.Errorf("task should still be open while waiting, got %s", got.Status)
	}

	cardSvc := cards.ServiceForGating()
	// Someone outside the task's role can't see the card, let alone approve it.
	if _, err := cardSvc.ResolveDecision(w.ctx, w.omar, card.ID, "approve", nil); err == nil {
		t.Fatal("a person outside the task's role must not be able to approve")
	}
	// Nor can the agent approve its own call.
	if _, err := cardSvc.ResolveDecision(w.ctx, w.callerFor(promo.UserID), card.ID, "approve", nil); !errors.Is(err, cards.ErrAgentCannotResolve) {
		t.Fatalf("agent resolving its own card: err = %v, want ErrAgentCannotResolve", err)
	}
	if len(w.slack.Captured) != 0 {
		t.Fatalf("refused approvals must not run the call, got %+v", w.slack.Captured)
	}

	if _, err := cardSvc.ResolveDecision(w.ctx, w.maya, card.ID, "approve", nil); err != nil {
		t.Fatalf("approving as a member of the task's role: %v", err)
	}
	if len(w.slack.Captured) != 1 || w.slack.Captured[0].Channel != "C0PROMO" ||
		w.slack.Captured[0].Text != "Trivia night is Thursday at 7!" {
		t.Fatalf("approval should run the post exactly once, got %+v", w.slack.Captured)
	}

	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Posted the announcement.", "outcome": OutcomeDone}))
	w.runDue()

	after := w.onlyRun()
	if after.Status != StatusCompleted {
		t.Fatalf("run status after resume = %s (error %q), want completed", after.Status, after.Error)
	}
	if after.SessionID == nil || *after.SessionID != *run.SessionID {
		t.Errorf("resume must continue the same session: before %v, after %v", run.SessionID, after.SessionID)
	}
	if after.InputTokens != 2000 {
		t.Errorf("usage should add up across the resume: input tokens = %d, want 2000", after.InputTokens)
	}
	calls := w.llm.calls()
	if len(calls) != 2 {
		t.Fatalf("model calls = %d, want 2 (one before the gate, one after)", len(calls))
	}
	resumed := requestText(t, calls[1])
	for _, want := range []string{"HALTED", "was resolved with option", "Message posted to C0PROMO"} {
		if !strings.Contains(resumed, want) {
			t.Errorf("resumed request should replay the session and the approval result; missing %q", want)
		}
	}
	if len(w.slack.Captured) != 1 {
		t.Errorf("resuming must not post again, got %d messages", len(w.slack.Captured))
	}
	got, events := w.taskNow(tk.ID)
	if got.Status != "done" {
		t.Errorf("task status = %s, want done", got.Status)
	}
	if c := commentsBy(events, promo.UserID); !slices.Equal(c, []string{"Posted the announcement."}) {
		t.Errorf("agent comments = %q", c)
	}
	if len(w.pendingCards()) != 0 {
		t.Errorf("no card should be left pending")
	}
}
