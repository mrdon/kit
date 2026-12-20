package agents

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/models"
)

// subMarker is in the system prompt of every subagent and of nothing else.
const subMarker = "You are a subagent: a short-lived helper"

func isSubReq(t *testing.T, req anthropic.Request) bool {
	t.Helper()
	return strings.Contains(requestText(t, req), subMarker)
}

// splitCalls separates the model calls of a run into the parent's and
// its subagents'.
func (w *world) splitCalls() (parent, sub []anthropic.Request) {
	w.t.Helper()
	for _, c := range w.llm.calls() {
		if isSubReq(w.t, c) {
			sub = append(sub, c)
		} else {
			parent = append(parent, c)
		}
	}
	return parent, sub
}

// subagentEvents returns a run's recorded subagent events.
func (w *world) subagentEvents(run Run) []map[string]any {
	w.t.Helper()
	if run.SessionID == nil {
		w.t.Fatalf("run has no session")
	}
	events, err := models.GetSessionEvents(w.ctx, w.pool, w.tenant.ID, *run.SessionID)
	if err != nil {
		w.t.Fatalf("loading events: %v", err)
	}
	var out []map[string]any
	for _, e := range events {
		if e.EventType != models.EventTypeSubagent {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(e.Data, &m); err != nil {
			w.t.Fatalf("decoding event: %v", err)
		}
		out = append(out, m)
	}
	return out
}

func finishRun() anthropic.Response {
	return callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone})
}

func subCall(extra map[string]any) anthropic.Response {
	in := map[string]any{"instructions": "Summarise the input in one line.", "input": "The input.", "tools": []any{"load_skill"}}
	maps.Copy(in, extra)
	return callTool(toolRunSubagent, in)
}

func TestSubagent_ReturnsItsFinalTextWithoutTheChartersOrTheTask(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Delegator", toolRunSubagent)
	w.assign("Plan the Friday launch", a.UserID)
	w.llm.script(subCall(map[string]any{"input": "Draft: free pizza Friday."}), say("SUB ANSWER"), finishRun())
	w.runDue()

	if r := w.onlyRun(); r.Status != StatusCompleted {
		t.Fatalf("run = %s (%q)", r.Status, r.Error)
	}
	parent, sub := w.splitCalls()
	if len(sub) != 1 || len(parent) != 2 {
		t.Fatalf("model calls: %d parent, %d subagent; want 2 and 1", len(parent), len(sub))
	}
	if got := lastToolResult(t, parent[1]); got != "SUB ANSWER" {
		t.Errorf("the parent was handed %q, want the subagent's text", got)
	}
	text := requestText(t, sub[0])
	for _, leak := range []string{"Write promo copy for events", "Plan the Friday launch", "Delegator"} {
		if strings.Contains(text, leak) {
			t.Errorf("the subagent's request carries the parent's %q", leak)
		}
	}
	for _, want := range []string{"Summarise the input in one line.", "Draft: free pizza Friday."} {
		if !strings.Contains(text, want) {
			t.Errorf("the subagent's request lacks %q", want)
		}
	}
	if sub[0].Model != anthropic.ModelSonnet() || sub[0].Model != parent[0].Model {
		t.Errorf("subagent model %q, want the parent's %q", sub[0].Model, parent[0].Model)
	}
	var names []string
	for _, tool := range sub[0].Tools {
		names = append(names, tool.Name)
	}
	if !slices.Equal(names, []string{"load_skill"}) {
		t.Errorf("subagent tools = %v, want only load_skill", names)
	}
}

func TestSubagent_TheTranscriptIsRecordedUnderTheRunAndNotReplayed(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Delegator", toolRunSubagent)
	w.assign("Plan", a.UserID)
	w.llm.script(subCall(nil), callTool("load_skill", map[string]any{"skill_id": "nope"}), say("ok"), finishRun())
	w.runDue()

	events := w.subagentEvents(w.onlyRun())
	var phases []string
	for _, e := range events {
		phases = append(phases, e["phase"].(string))
	}
	want := []string{"start", "turn", "tool_results", "turn", "end"}
	if !slices.Equal(phases, want) {
		t.Fatalf("phases = %v, want %v", phases, want)
	}
	id := events[0]["call_id"]
	for _, e := range events {
		if e["call_id"] != id {
			t.Errorf("events of one call carry different ids: %v", e["call_id"])
		}
	}
	if events[len(events)-1]["text"] != "ok" {
		t.Errorf("end event = %v", events[len(events)-1])
	}
	// The parent's history replay ignores them: its own second request
	// (before the parent turn that follows) holds none of the subagent's turns.
	parent, _ := w.splitCalls()
	if strings.Contains(requestText(t, parent[len(parent)-1]), "nope") {
		t.Error("the subagent's turns leaked into the parent's conversation")
	}
}

func TestSubagent_RefusesToolsAKindMayNotHave(t *testing.T) {
	w := newWorld(t)
	held := []string{toolRunSubagent, "route_task", "save_memory", "forget_memory", "create_task", "add_task_comment",
		"complete_task", "create_decision", "create_briefing", "post_to_channel", "send_email", "dm_user", "web_fetch", "save_script"}
	a := w.agent("Delegator", held...)
	w.assign("Try them all", a.UserID)
	disallowed := append(slices.Clone(held), toolFinishTaskRun, "reply_in_thread")
	for _, name := range disallowed {
		w.llm.script(subCall(map[string]any{"tools": []any{"load_skill", name}}))
	}
	w.llm.script(finishRun())
	w.runDue()

	parent, sub := w.splitCalls()
	if len(sub) != 0 {
		t.Fatalf("%d subagent model calls: a refused call must not start a subagent", len(sub))
	}
	for i, name := range disallowed {
		got := lastToolResult(t, parent[i+1])
		if !strings.Contains(got, "not allowed for a subagent") || !strings.Contains(got, name) || !strings.Contains(got, "Tools you can pass:") {
			t.Errorf("%s: result = %q, want a refusal naming it and what is allowed", name, got)
		}
	}
}

func TestSubagent_RefusesAToolTheParentLacksAndAnUnknownOne(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Delegator", toolRunSubagent, "find_user")
	w.assign("Try", a.UserID)
	w.llm.script(
		subCall(map[string]any{"tools": []any{"list_tasks"}}),
		subCall(map[string]any{"tools": []any{"frobnicate"}}),
		subCall(map[string]any{"tools": []any{}}),
		subCall(map[string]any{"tools": []any{"find_user"}}), say("fine"),
		finishRun())
	w.runDue()

	parent, sub := w.splitCalls()
	if len(sub) != 1 {
		t.Fatalf("subagent calls = %d, want only the last, valid one", len(sub))
	}
	if got := lastToolResult(t, parent[1]); !strings.Contains(got, "you do not hold it") || !strings.Contains(got, "Tools you can pass: find_user, get_memory, load_skill, load_skill_file") {
		t.Errorf("a tool the parent lacks: %q", got)
	}
	if got := lastToolResult(t, parent[2]); !strings.Contains(got, "not a tool a subagent can have") {
		t.Errorf("an unknown tool: %q", got)
	}
	if got := lastToolResult(t, parent[3]); !strings.Contains(got, "tools is empty") {
		t.Errorf("no tools: %q", got)
	}
}

func TestSubagent_AllowedToolsAreExactlyReadsAndTheSandboxKinds(t *testing.T) {
	sandbox := []string{"bash", "read_file", "write_file", "edit_file", "glob", "run_script", "load_skill", "load_skill_file"}
	for name, effect := range toolEffects() {
		kind := subagentToolKind(name)
		switch {
		case slices.Contains(sandbox, name):
			if kind != "sandbox" {
				t.Errorf("%s should be allowed as a sandbox tool", name)
			}
		case effect == "read" && name != toolRunSubagent:
			if kind != "read" {
				t.Errorf("read tool %s should be allowed", name)
			}
		case kind != "":
			t.Errorf("%s (%s) is allowed in a subagent but is neither read nor sandbox", name, effect)
		}
	}
	if subagentToolKind("an_unclassified_tool") != "" {
		t.Error("an unclassified tool must be refused")
	}
}

func TestSubagent_ModelNeverDearerThanTheParents(t *testing.T) {
	haiku, sonnet, opus := anthropic.ModelHaiku(), anthropic.ModelSonnet(), anthropic.ModelOpus()
	for _, c := range []struct {
		parent, ask string
		ok          bool
	}{
		{sonnet, "", true}, {sonnet, "anthropic:haiku", true}, {sonnet, "haiku", true}, {sonnet, "sonnet", true},
		{sonnet, "anthropic:opus", false}, {sonnet, "claude-fable-5-2", false}, {sonnet, "some-future-model", false},
		{haiku, "sonnet", false}, {haiku, "haiku", true}, {opus, "sonnet", true}, {opus, "anthropic:opus", true},
		{sonnet, "openai:gpt", false},
	} {
		_, err := resolveSubagentModel(c.ask, c.parent)
		if (err == nil) != c.ok {
			t.Errorf("parent %s asking %q: err = %v, want ok=%v", c.parent, c.ask, err, c.ok)
		}
	}
}

func TestSubagent_PricierModelRefusedAndCheaperUsedEndToEnd(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Delegator", toolRunSubagent)
	w.assign("Models", a.UserID)
	w.llm.script(
		subCall(map[string]any{"model": "anthropic:opus"}),
		subCall(map[string]any{"model": "anthropic:haiku"}), say("cheap answer"),
		finishRun())
	w.runDue()

	parent, sub := w.splitCalls()
	if got := lastToolResult(t, parent[1]); !strings.Contains(got, "costs more than yours") {
		t.Errorf("opus from a sonnet parent: %q", got)
	}
	if len(sub) != 1 || sub[0].Model != anthropic.ModelHaiku() {
		t.Fatalf("subagent calls = %d on %v, want one on haiku", len(sub), sub)
	}
}

func TestSubagent_TurnCap(t *testing.T) {
	loop := func(n int) []anthropic.Response {
		var out []anthropic.Response
		for range n {
			out = append(out, callTool("load_skill", map[string]any{"skill_id": "nope"}))
		}
		return out
	}
	t.Run("default is ten", func(t *testing.T) {
		w := newWorld(t)
		a := w.agent("Delegator", toolRunSubagent)
		w.assign("Cap", a.UserID)
		w.llm.script(subCall(nil))
		w.llm.script(loop(10)...)
		w.llm.script(finishRun())
		w.runDue()
		parent, sub := w.splitCalls()
		if len(sub) != 10 || len(parent) != 2 {
			t.Fatalf("calls: %d parent, %d subagent; want 2 and 10", len(parent), len(sub))
		}
		if got := lastToolResult(t, parent[1]); !strings.Contains(got, "all 10 of its turns") {
			t.Errorf("parent was told %q", got)
		}
	})
	t.Run("a smaller cap holds", func(t *testing.T) {
		w := newWorld(t)
		a := w.agent("Delegator", toolRunSubagent)
		w.assign("Cap", a.UserID)
		w.llm.script(subCall(map[string]any{"max_turns": 3}))
		w.llm.script(loop(5)...)
		w.llm.script(finishRun())
		w.runDue()
		if _, sub := w.splitCalls(); len(sub) != 3 {
			t.Fatalf("subagent calls = %d, want 3", len(sub))
		}
	})
	t.Run("past thirty is refused", func(t *testing.T) {
		w := newWorld(t)
		a := w.agent("Delegator", toolRunSubagent)
		w.assign("Cap", a.UserID)
		w.llm.script(subCall(map[string]any{"max_turns": 31}), subCall(map[string]any{"max_turns": -1}), finishRun())
		w.runDue()
		parent, sub := w.splitCalls()
		if len(sub) != 0 || !strings.Contains(lastToolResult(t, parent[1]), "between 1 and 30") || !strings.Contains(lastToolResult(t, parent[2]), "between 1 and 30") {
			t.Fatalf("a cap outside 1-30 should be refused; %d subagent calls", len(sub))
		}
	})
}

func TestSubagent_SpendIsChargedToTheParentRun(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Delegator", toolRunSubagent)
	w.assign("Cost", a.UserID)
	w.llm.script(subCall(map[string]any{"model": "anthropic:haiku"}), say("x"), finishRun())
	w.runDue()

	use := anthropic.Usage{InputTokens: 1000, OutputTokens: 100} // what the scripted model reports
	parentCost, _ := anthropic.EstimateCost(anthropic.ModelSonnet(), use)
	subCost, _ := anthropic.EstimateCost(anthropic.ModelHaiku(), use)
	run := w.onlyRun()
	want := 2*parentCost + subCost
	if diff := run.CostUSD - want; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("run cost = %v, want %v: two sonnet turns and one haiku turn", run.CostUSD, want)
	}
	if run.InputTokens != 3000 || run.OutputTokens != 300 {
		t.Errorf("run tokens = %d in / %d out, want the subagent's counted too (3000/300)", run.InputTokens, run.OutputTokens)
	}
}

func TestSubagent_RefusedOnceTheBudgetIsSpent(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Delegator", toolRunSubagent)
	budget := 0.01 // one sonnet turn costs 0.003: the run starts, then runs dry on the fourth
	if _, err := w.svc.Update(w.ctx, w.admin, a.UserID.String(), UpdateInput{DailyBudgetUSD: &budget}); err != nil {
		t.Fatalf("setting budget: %v", err)
	}
	w.assign("Budget", a.UserID)
	w.llm.script(
		subCall(nil),
		callTool("load_skill", map[string]any{"skill_id": "nope"}),
		callTool("load_skill", map[string]any{"skill_id": "nope"}),
		callTool("load_skill", map[string]any{"skill_id": "nope"}), // 0.003 x4 = 0.012: spent
		subCall(nil), // refused up front
		finishRun())
	w.runDue()

	parent, sub := w.splitCalls()
	if len(sub) != 3 {
		t.Fatalf("subagent model calls = %d, want 3: it must stop when the budget is spent", len(sub))
	}
	if got := lastToolResult(t, parent[1]); !strings.Contains(got, "daily budget") || !strings.Contains(got, "the subagent stopped") {
		t.Errorf("the first call's result: %q", got)
	}
	if got := lastToolResult(t, parent[2]); !strings.Contains(got, "daily budget") || strings.Contains(got, "stopped") {
		t.Errorf("the second call should be refused before it starts: %q", got)
	}
	if r := w.onlyRun(); r.Status != StatusCompleted {
		t.Errorf("run = %s (%q): the parent can still finish", r.Status, r.Error)
	}
}

func TestSubagent_NotOnMCPAndNotWithoutARun(t *testing.T) {
	w := newWorld(t)
	for _, tool := range instance.RegisterMCPTools(w.pool, nil) {
		if tool.Tool.Name == toolRunSubagent {
			t.Fatal("run_subagent is agent-run-only and must not be on MCP")
		}
	}
	if !strings.Contains(subagentTools[0].Description, "no MCP version") {
		t.Error("the tool's description should say it is agent-run-only")
	}
	if _, ok := ToolEffect(toolRunSubagent); !ok || !isGrantable(toolRunSubagent) {
		t.Error("run_subagent must be grantable to an agent")
	}
}

// A call's usage is written to the run when the call ends, not only when
// the stretch does, so a crash after it cannot lose it.
func TestSubagent_UsageIsRecordedWhenTheCallEnds(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Delegator", toolRunSubagent)
	w.assign("Record", a.UserID)
	var atParentTurn2 float64
	w.llm.onCall = func(n int) {
		if n == 3 { // the parent's second turn: the subagent is done, the stretch is not
			_ = w.pool.QueryRow(w.ctx, `SELECT cost_usd::float8 FROM agent_runs WHERE tenant_id = $1`, w.tenant.ID).Scan(&atParentTurn2)
		}
	}
	w.llm.script(subCall(map[string]any{"model": "anthropic:haiku"}), say("x"), finishRun())
	w.runDue()

	subCost, _ := anthropic.EstimateCost(anthropic.ModelHaiku(), anthropic.Usage{InputTokens: 1000, OutputTokens: 100})
	if d := atParentTurn2 - subCost; d > 1e-9 || d < -1e-9 {
		t.Errorf("run cost when the parent's next turn began = %v, want the subagent's %v already written", atParentTurn2, subCost)
	}
	parentCost, _ := anthropic.EstimateCost(anthropic.ModelSonnet(), anthropic.Usage{InputTokens: 1000, OutputTokens: 100})
	want := 2*parentCost + subCost
	if d := w.onlyRun().CostUSD - want; d > 1e-9 || d < -1e-9 {
		t.Errorf("final run cost = %v, want %v (nothing counted twice)", w.onlyRun().CostUSD, want)
	}
}

func TestSubagent_StartEventKeepsAPreviewNotThePrompt(t *testing.T) {
	w := newWorld(t)
	w.slopSkill(reviewPreset)
	a := w.agent("Delegator", toolRunSubagent)
	w.assign("Preview", a.UserID)
	long := strings.Repeat("rubric ", 400)
	w.llm.script(
		subCall(map[string]any{"instructions": long, "input": strings.Repeat("draft ", 400)}), say("one"),
		callTool(toolRunSubagent, presetCall(nil)), say("two"),
		finishRun())
	w.runDue()

	var starts []map[string]any
	for _, e := range w.subagentEvents(w.onlyRun()) {
		if e["phase"] == "start" {
			starts = append(starts, e)
		}
	}
	if len(starts) != 2 {
		t.Fatalf("%d start events, want 2", len(starts))
	}
	free := starts[0]
	if _, has := free["instructions"]; has {
		t.Error("the start event stores the full instructions")
	}
	if free["instructions_chars"].(float64) != float64(len(strings.TrimSpace(long))) || free["input_chars"].(float64) != 2399 {
		t.Errorf("lengths = %v / %v", free["instructions_chars"], free["input_chars"])
	}
	for _, k := range []string{"instructions_preview", "input_preview"} {
		if n := len([]rune(free[k].(string))); n > 501 || n < 400 {
			t.Errorf("%s is %d runes, want about 500", k, n)
		}
	}
	if starts[1]["preset"] != "ai-slop-detector/review" || free["preset"] != "" {
		t.Errorf("preset names = %q / %q", free["preset"], starts[1]["preset"])
	}
}
