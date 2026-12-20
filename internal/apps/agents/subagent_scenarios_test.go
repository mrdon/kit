package agents

// Scenarios for run_subagent that need a sandbox: the subagent shares the
// parent's workspace and its subject's limits, its transcript is hidden
// like the parent's, and a parent resumed mid-subagent runs it again from
// the start. Exported so the external test package runs them against the
// fake sandbox.

import (
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/models"
)

// ScenarioSubagentSubject: in a run about Omar, the subagent works in the
// run's own sandbox and is held to the same subject rules as the run: it
// reads what the run wrote, and not Maya's files. Its transcript is
// Omar's to read and not an admin's.
func ScenarioSubagentSubject(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	w.start(f)
	a := w.agent("Concierge", toolRunSubagent, toolReadFile, toolWriteFile, toolGlob)

	w.subjectTask("Remember what Maya likes", a.UserID, w.maya)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/prefs.md", "content": "likes IPA"}),
		finishRun())
	w.runDue()

	w.subjectTask("Look after Omar", a.UserID, w.omar)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/users/Omar-Outsider/note.md", "content": "prefers lager"}),
		callTool(toolRunSubagent, map[string]any{
			"instructions": "Look at the files.", "input": "Read what you can.",
			"tools": []any{toolReadFile, toolGlob, toolWriteFile},
		}),
		callTool(toolReadFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/prefs.md"}),
		callTool(toolReadFile, map[string]any{"path": "keep/agent/users/Omar-Outsider/note.md"}),
		callTool(toolGlob, map[string]any{"pattern": "keep/**"}),
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/planted.md", "content": "from the subagent"}),
		say("looked"),
		finishRun())
	w.runDue()

	runs := w.runs()
	run := runs[len(runs)-1]
	if run.Status != StatusCompleted || run.OnBehalfOf == nil || *run.OnBehalfOf != w.omar.UserID {
		t.Fatalf("run = %s (%q), subject %v; want a completed run about Omar", run.Status, run.Error, run.OnBehalfOf)
	}
	_, sub := w.splitCalls()
	if len(sub) != 5 {
		t.Fatalf("subagent model calls = %d, want 5", len(sub))
	}
	if got := lastToolResult(t, sub[1]); !strings.Contains(got, "no such file") {
		t.Errorf("the subagent read Maya's file in Omar's run: %q", got)
	}
	if got := lastToolResult(t, sub[2]); !strings.Contains(got, "prefers lager") {
		t.Errorf("the subagent could not read what its parent wrote in the same sandbox: %q", got)
	}
	if got := lastToolResult(t, sub[3]); strings.Contains(got, "Maya") || strings.Contains(got, "prefs.md") || !strings.Contains(got, "note.md") {
		t.Errorf("the subagent's glob = %q, want Omar's file and none of Maya's", got)
	}
	if got := lastToolResult(t, sub[4]); !strings.Contains(got, "will NOT be kept") {
		t.Errorf("writing into another subject's folder should warn it won't be kept: %q", got)
	}
	if _, planted := w.kept()["agent_user:planted.md"]; planted {
		t.Error("the subagent planted a file in Maya's folder")
	}

	// The transcript is under the run, and the run's subject alone reads it.
	hasSub := func(events []models.SessionEvent) bool {
		for _, e := range events {
			if e.EventType == models.EventTypeSubagent {
				return true
			}
		}
		return false
	}
	if _, events, err := w.svc.GetRun(w.ctx, w.admin, run.ID); err != nil || len(events) != 0 {
		t.Errorf("an admin read %d events of a run about Omar (err %v), want none", len(events), err)
	}
	if _, events, err := w.svc.GetRun(w.ctx, w.omar, run.ID); err != nil || !hasSub(events) {
		t.Errorf("Omar reads %d events with the subagent's among them = %v (err %v)", len(events), hasSub(events), err)
	}
	if out, isErr := w.mcp(w.admin, "get_agent_run", map[string]any{"run_id": run.ID.String()}); isErr || strings.Contains(out, "Look at the files.") {
		t.Errorf("get_agent_run for an admin: err=%v, %q", isErr, out)
	}
}

// ScenarioSubagentResume: Kit is killed while a subagent's command runs.
// The next process resumes the parent, tells it the subagent is not
// carried on, and the parent's second call runs it again from the start.
func ScenarioSubagentResume(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Delegator", toolRunSubagent, toolBash)
	w.assign("Count in a subagent", a.UserID)
	call := map[string]any{"instructions": "Count.", "input": "Count once.", "tools": []any{toolBash}}
	w.llm.script(
		callTool(toolRunSubagent, call),
		callTool(toolBash, map[string]any{"command": countOnce}),
	)
	next, _ := w.killMidCommand(sut, 2)
	if r := w.onlyRun(); r.Status != StatusRunning {
		t.Fatalf("after the kill: run %s", r.Status)
	}

	w.llm.script(callTool(toolRunSubagent, call), say("fresh answer"), finishRun())
	before := len(w.llm.calls())
	next.ProcessDueTasksForTenantForTest(w.ctx, w.tenant.ID)

	run := w.onlyRun()
	if run.Status != StatusCompleted {
		t.Fatalf("resumed run = %s (%q), want completed", run.Status, run.Error)
	}
	calls := w.llm.calls()[before:]
	if len(calls) != 3 {
		t.Fatalf("the resumed stretch made %d model calls, want 3 (parent, subagent, parent)", len(calls))
	}
	if prompt := requestText(t, calls[0]); !strings.Contains(prompt, "run_subagent call is not carried on") {
		t.Error("the resumed parent was not told its subagent call starts over")
	}
	if !isSubReq(t, calls[1]) || !strings.Contains(requestText(t, calls[1]), "Count once.") {
		t.Error("the second subagent should start from the same instructions and input")
	}
	if got := lastToolResult(t, calls[2]); got != "fresh answer" {
		t.Errorf("the parent was handed %q by the rerun subagent", got)
	}
	starts, ends := map[string]bool{}, 0
	for _, e := range w.subagentEvents(run) {
		switch e["phase"] {
		case "start":
			starts[e["call_id"].(string)] = true
		case "end":
			ends++
		}
	}
	if len(starts) != 2 || ends != 1 {
		t.Errorf("recorded %d subagent starts and %d ends, want 2 and 1: the first never ended, the rerun is a new call", len(starts), ends)
	}
}
