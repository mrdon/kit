package agents

// A scheduled run's workspace: the same sandbox, kept files and sync-back
// a task run gets, and for a run about one person, that person's files
// only. Exported scenarios, run against the fake sandbox and a real
// runner from the external test package.

import (
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
)

// ScenarioCronWorkspace: a scheduled run writes keep/agent/report.csv
// and it is saved when the run ends; the schedule's next run is told the
// file exists and reads it. What sync-back refused is noted on the run,
// which has no task to carry a comment.
func ScenarioCronWorkspace(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	noStartDelay(t)
	sut := w.start(f)
	a := w.agent("Reporter", toolBash, toolReadFile, toolWriteFile)
	s := w.schedule(a.Name, "Write the MORNING-REPORT.", "")

	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/report.csv", "content": "day,sales\nmon,3\n"}),
		callTool(toolBash, map[string]any{"command": "printf 'tue,5\\n' >> ../keep/agent/report.csv && " +
			"ln -s /etc/passwd ../keep/agent/link && echo scratch > note.txt && cat ../keep/agent/report.csv"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Report written.", "outcome": OutcomeDone}),
	)
	w.fire(s)

	run1 := w.onlyRun()
	if run1.Trigger != TriggerCron || run1.TaskID != nil || run1.Status != StatusCompleted {
		t.Fatalf("run = trigger %q task %v status %q (%q), want a completed scheduled run", run1.Trigger, run1.TaskID, run1.Status, run1.Error)
	}
	calls := w.llm.calls()
	if len(calls) != 3 {
		t.Fatalf("model calls = %d, want 3", len(calls))
	}
	first := requestText(t, calls[0])
	for _, want := range []string{"### Your files", "/workspace/keep/", "started by your schedule"} {
		if !strings.Contains(first, want) {
			t.Errorf("a scheduled run's prompt is missing %q", want)
		}
	}
	if got := lastToolResult(t, calls[2]); !strings.Contains(got, "tue,5") {
		t.Errorf("bash in a scheduled run returned %q", got)
	}
	kept := w.kept()
	if got := kept["agent:report.csv"]; got != "day,sales\nmon,3\ntue,5\n" || len(kept) != 1 {
		t.Errorf("kept = %v (report.csv %q), want only the report, saved through sync-back", keys(kept), got)
	}
	if file := w.ownFile(a.UserID, "report.csv"); file.RunID == nil || *file.RunID != run1.ID {
		t.Errorf("report.csv run = %v, want the scheduled run %s", file.RunID, run1.ID)
	}
	if !strings.HasPrefix(run1.Summary, "Report written.") || !strings.Contains(run1.Summary, `"keep/agent/link" was not kept`) {
		t.Errorf("the run's summary should say what was not kept; got %q", run1.Summary)
	}
	if sut.Opened() != 1 || sut.Live() != 0 {
		t.Errorf("sandbox sessions: %d opened, %d live; want one, closed when the run ended", sut.Opened(), sut.Live())
	}

	// The schedule comes round again.
	w.llm.script(
		callTool(toolReadFile, map[string]any{"path": "keep/agent/report.csv"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Read it.", "outcome": OutcomeDone}),
	)
	w.fire(s)
	calls = w.llm.calls()
	if len(calls) != 5 {
		t.Fatalf("model calls = %d, want 5", len(calls))
	}
	if p := requestText(t, calls[3]); !strings.Contains(p, "keep/agent/report.csv") || !strings.Contains(p, shortID(run1.ID)) {
		t.Error("the next scheduled run's prompt should list the kept file and the run that made it")
	}
	if got := lastToolResult(t, calls[4]); !strings.Contains(got, "mon,3") || !strings.Contains(got, "tue,5") {
		t.Errorf("the next scheduled run read %q, want the kept file", got)
	}
	if sut.Opened() != 2 || sut.Live() != 0 {
		t.Errorf("sandbox sessions: %d opened, %d live; want a second one, closed", sut.Opened(), sut.Live())
	}
}

// requestsAbout returns the model requests, from the nth on, that
// mention needle (want true) or do not.
func (w *world) requestsAbout(from int, needle string, want bool) []anthropic.Request {
	var out []anthropic.Request
	for _, c := range w.llm.calls()[from:] {
		if strings.Contains(requestText(w.t, c), needle) == want {
			out = append(out, c)
		}
	}
	return out
}

// ScenarioCronSubjectFiles: a schedule fans out to one run per person,
// and each run's sandbox holds that person's files only. Maya's files
// are not in Omar's run by index, read, glob or write; her own run has
// them.
func ScenarioCronSubjectFiles(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	noStartDelay(t)
	sut := w.start(f)
	a := w.agent("Concierge", toolReadFile, toolWriteFile, toolGlob)

	// A task run for Maya keeps a file about her.
	w.subjectTask("Remember what Maya likes", a.UserID, w.maya)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/prefs.md", "content": "likes IPA"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Noted.", "outcome": OutcomeDone}),
	)
	w.runDue()
	if kept := w.kept(); kept["agent_user:prefs.md"] != "likes IPA" {
		t.Fatalf("kept = %v, want Maya's file in the agent_user scope", kept)
	}
	n, opened := len(w.llm.calls()), sut.Opened()

	w.people("test_cron_people", w.maya, w.omar)
	s := w.schedule(a.Name, "Look after each person.", "test_cron_people")
	finish := callTool(toolFinishTaskRun, map[string]any{"summary": "Looked after.", "outcome": OutcomeDone})
	w.routeScripts(
		scriptFor{needle: "Omar-Outsider", steps: []anthropic.Response{
			callTool(toolReadFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/prefs.md"}),
			callTool(toolGlob, map[string]any{"pattern": "keep/**"}),
			callTool(toolWriteFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/planted.md", "content": "from Omar's run"}),
			callTool(toolWriteFile, map[string]any{"path": "keep/agent/users/Omar-Outsider/note.md", "content": "prefers lager"}),
			finish,
		}},
		scriptFor{needle: "This run is for: Maya Marketing", steps: []anthropic.Response{
			callTool(toolReadFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/prefs.md"}),
			finish,
		}},
	)
	w.fire(s)
	for _, r := range w.runs() {
		if r.Status != StatusCompleted {
			t.Fatalf("run %s (subject %v) = %s (%q)", r.ID, r.OnBehalfOf, r.Status, r.Error)
		}
	}

	omar := w.requestsAbout(n, "Omar-Outsider", true)
	if len(omar) != 5 {
		t.Fatalf("model calls in Omar's run = %d, want 5", len(omar))
	}
	if p := requestText(t, omar[0]); strings.Contains(p, "prefs.md") || !strings.Contains(p, "keep/agent/users/Omar-Outsider/") {
		t.Error("Omar's run should be told where his files go and be shown none of Maya's")
	}
	if got := lastToolResult(t, omar[1]); !strings.Contains(got, "no such file") {
		t.Errorf("Maya's file was loaded into Omar's sandbox: %s", got)
	}
	if got := lastToolResult(t, omar[2]); strings.Contains(got, "prefs.md") || strings.Contains(got, "Maya") {
		t.Errorf("glob in Omar's sandbox found Maya's files: %s", got)
	}
	if got := lastToolResult(t, omar[3]); !strings.Contains(got, "will NOT be kept") {
		t.Errorf("writing into another subject's folder should warn it won't be kept: %s", got)
	}

	maya := w.requestsAbout(n, "Omar-Outsider", false)
	if len(maya) != 2 {
		t.Fatalf("model calls in Maya's run = %d, want 2", len(maya))
	}
	if p := requestText(t, maya[0]); !strings.Contains(p, "keep/agent/users/Maya-Marketing/prefs.md") {
		t.Error("Maya's scheduled run should list her file")
	}
	if got := lastToolResult(t, maya[1]); !strings.Contains(got, "likes IPA") {
		t.Errorf("Maya's scheduled run read %q", got)
	}

	kept := w.kept()
	if _, planted := kept["agent_user:planted.md"]; planted || kept["agent_user:note.md"] != "prefers lager" || len(kept) != 2 {
		t.Errorf("kept = %v, want Maya's prefs.md and Omar's note.md only", keys(kept))
	}
	var subject string
	if err := w.pool.QueryRow(w.ctx, `SELECT subject_user_id::text FROM files WHERE tenant_id = $1 AND path = 'note.md'`,
		w.tenant.ID).Scan(&subject); err != nil || subject != w.omar.UserID.String() {
		t.Errorf("note.md belongs to subject %q (err %v), want Omar", subject, err)
	}
	if got := sut.Opened() - opened; got != 2 || sut.Live() != 0 {
		t.Errorf("sandbox sessions: %d opened by the schedule, %d live; want one per person, closed", got, sut.Live())
	}
}
