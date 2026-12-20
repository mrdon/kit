package agents

import (
	"strings"
	"testing"
)

// ScenarioFinishHeldAfterFailedWorkspaceCall: finish_task_run sent in the
// same turn as a workspace call that failed is not run, as with any
// other tool. A failed call here is one that returned an error (a file
// that is not there) and also a command that ran and did not succeed:
// the model wrote its summary before it could see either.
func ScenarioFinishHeldAfterFailedWorkspaceCall(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Number Cruncher", toolBash, toolReadFile, toolWriteFile)
	tk := w.assign("Crunch the numbers", a.UserID)
	finish := func(summary string) map[string]any {
		return map[string]any{"summary": summary, "outcome": OutcomeDone}
	}
	w.llm.script(
		callTools(
			callTool(toolBash, map[string]any{"command": "echo boom >&2; exit 3"}),
			callTool(toolFinishTaskRun, finish("CLAIMED-TOO-EARLY the numbers are crunched."))),
		callTools(
			callTool(toolReadFile, map[string]any{"path": "keep/agent/missing.csv"}),
			callTool(toolFinishTaskRun, finish("CLAIMED-TOO-EARLY read the file."))),
		callTools(
			callTool(toolBash, map[string]any{"command": "echo 42 > ../keep/agent/answer.txt"}),
			callTool(toolFinishTaskRun, finish("The answer is in keep/agent/answer.txt."))),
	)
	w.runDue()

	calls := w.llm.calls()
	if len(calls) != 3 {
		t.Fatalf("model calls = %d, want 3: neither early finish may have ended the run", len(calls))
	}
	second, third := requestText(t, calls[1]), requestText(t, calls[2])
	if !strings.Contains(second, "exit code: 3") || !strings.Contains(second, "not run: "+toolBash+" failed above") {
		t.Errorf("after a command that exited 3 the model should see the result and that its finish was held back:\n%s", second)
	}
	if !strings.Contains(third, "no such file") || !strings.Contains(third, "not run: "+toolReadFile+" failed above") {
		t.Errorf("after a failed read the model should be told its finish was held back:\n%s", third)
	}
	run := w.onlyRun()
	if run.Status != StatusCompleted || !strings.HasPrefix(run.Summary, "The answer is in keep/agent/answer.txt.") {
		t.Fatalf("run = %s with summary %q, want completed on the summary sent with the call that worked", run.Status, run.Summary)
	}
	_, events := w.taskNow(tk.ID)
	for _, said := range commentsBy(events, a.UserID) {
		if strings.Contains(said, "CLAIMED-TOO-EARLY") {
			t.Errorf("a summary written before its call failed reached the task: %q", said)
		}
	}
	if got := w.kept()["agent:answer.txt"]; got != "42\n" {
		t.Errorf("kept answer.txt = %q, want the file the last turn wrote", got)
	}
	if sut.Opened() != 1 || sut.Live() != 0 {
		t.Errorf("sandbox sessions: %d opened, %d live; want one, closed", sut.Opened(), sut.Live())
	}
}
