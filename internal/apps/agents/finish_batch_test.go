package agents

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
)

// callTools is a model response that makes several tool calls in one
// turn, which is what a real model usually does with its last two.
func callTools(calls ...anthropic.Response) anthropic.Response {
	out := anthropic.Response{Type: "message", Role: "assistant", StopReason: "tool_use"}
	for _, c := range calls {
		for _, block := range c.Content {
			block.ID = "toolu_" + uuid.NewString()[:8]
			out.Content = append(out.Content, block)
		}
	}
	return out
}

// From the first live run: the model sent create_decision and
// finish_task_run together, the card call failed, and the run finished
// anyway with a summary that pointed the person at a card that did not
// exist. Now the finish call in that batch is not run: the model gets
// the error, fixes the card in the next turn, and finishes after that.
func TestRun_FinishInTheSameTurnAsAFailedCallIsNotRun(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Drafter", "create_decision")
	tk := w.assign("Draft the trivia post", a.UserID)
	card := func(recommended string) anthropic.Response {
		return callTool("create_decision", map[string]any{
			"title": "Use this draft?", "context": "Trivia is back on Thursday.",
			"options": []any{
				map[string]any{"option_id": "use", "label": "Use it"},
				map[string]any{"option_id": "skip", "label": "Skip", "sort_order": 1},
			},
			"recommended_option_id": recommended,
		})
	}
	w.llm.script(
		callTools(card("approve"), callTool(toolFinishTaskRun, map[string]any{
			"summary": "Drafted the post; it is on a card for you to approve.", "outcome": OutcomeBlocked})),
		card("use"),
		callTool(toolFinishTaskRun, map[string]any{"summary": "The draft is on the card \"Use this draft?\".", "outcome": OutcomeBlocked}),
	)
	w.runDue()

	calls := w.llm.calls()
	if len(calls) != 3 {
		t.Fatalf("model calls = %d, want 3: the first turn's finish must not have ended the run", len(calls))
	}
	second := requestText(t, calls[1])
	if !strings.Contains(second, "not run: create_decision failed above; fix it, then call finish_task_run in its own turn") {
		t.Errorf("the model was not told its finish call was held back; second request:\n%s", second)
	}
	if !strings.Contains(second, "the option ids are: use, skip") {
		t.Error("the card error should say what the valid ids are")
	}
	run := w.onlyRun()
	if run.Status != StatusCompleted || !strings.Contains(run.Summary, "Use this draft?") {
		t.Fatalf("run = %s with summary %q, want completed on the summary written after the card existed", run.Status, run.Summary)
	}
	if cards := w.pendingCards(); len(cards) != 1 || cards[0].Title != "Use this draft?" {
		t.Fatalf("pending cards = %+v, want the one the summary names", cards)
	}
	_, events := w.taskNow(tk.ID)
	for _, said := range commentsBy(events, a.UserID) {
		if strings.Contains(said, "for you to approve") {
			t.Errorf("the summary written before the card failed reached the task: %q", said)
		}
	}
}

// A finish call sent alongside calls that all succeed still ends the run
// in that turn: holding it back is only for a failure it could not have
// seen.
func TestRun_FinishInTheSameTurnAsSuccessfulCallsStillEndsTheRun(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "add_task_comment")
	tk := w.assign("Write a post", a.UserID)
	w.llm.script(callTools(
		callTool("add_task_comment", map[string]any{"task_id": tk.ID.String(), "content": "Draft: trivia is back."}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Drafted.", "outcome": OutcomeDone}),
	))
	w.runDue()

	if n := len(w.llm.calls()); n != 1 {
		t.Errorf("model calls = %d, want 1", n)
	}
	if run := w.onlyRun(); run.Status != StatusCompleted || run.Summary != "Drafted." {
		t.Errorf("run = %s / %q, want completed", run.Status, run.Summary)
	}
}

// The task's own priority is labelled as the task's, so "normal" is not
// read as the word to put on a card.
func TestRun_PromptLabelsTheTasksPriorityAsTheTasks(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	w.assign("Write a post", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}))
	w.runDue()
	prompt := requestText(t, w.llm.calls()[0])
	if !strings.Contains(prompt, `Task priority: `) || strings.Contains(prompt, `\nPriority: `) {
		t.Error("the task prompt should say \"Task priority:\", not a bare \"Priority:\"")
	}
	if !strings.Contains(prompt, "in a turn of its own") || !strings.Contains(prompt, "unless a tool result confirmed it") {
		t.Error("the run prompt should say to finish in a turn of its own and to claim only what a tool result confirmed")
	}
}

// get_agent_run, from Kit's loop and over MCP alike, shows what the run
// read from and wrote to the prompt cache, and leaves the model's opaque
// thinking signatures out of the transcript.
func TestGetAgentRun_ShowsCachedTokensAndNoThinkingSignatures(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	w.assign("Write a post", a.UserID)
	finish := callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone})
	finish.Content = append([]anthropic.Content{{
		Type: "thinking", Thinking: "One post, short.", Signature: strings.Repeat("U0lH", 100),
	}}, finish.Content...)
	finish.Usage = anthropic.Usage{InputTokens: 1200, OutputTokens: 340, CacheReadInputTokens: 56000, CacheCreationInputTokens: 7800}
	w.llm.script(finish)
	w.runDue()
	run := w.onlyRun()

	args := map[string]any{"run_id": run.ID.String()}
	overMCP := w.mustMCP(w.admin, "get_agent_run", args)
	inLoop, err := w.svc.callTool(w.ctx, w.admin, "get_agent_run", toolArgs(args), nil)
	if err != nil {
		t.Fatalf("get_agent_run as an agent tool: %v", err)
	}
	if overMCP != inLoop {
		t.Errorf("the two surfaces disagree:\nMCP:  %s\nloop: %s", overMCP, inLoop)
	}
	if !strings.Contains(overMCP, "1200 tokens in, 340 out; cached input: 56000 read, 7800 written") {
		t.Errorf("the token line should include cached input:\n%s", overMCP)
	}
	if strings.Contains(overMCP, "U0lH") {
		t.Errorf("the transcript still carries a thinking signature:\n%s", overMCP)
	}
	if !strings.Contains(overMCP, "One post, short.") || !strings.Contains(overMCP, toolFinishTaskRun) {
		t.Errorf("the transcript lost the thinking text or the tool call:\n%s", overMCP)
	}
}
