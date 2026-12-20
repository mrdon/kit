package agents

// A run about one person has that person's files only: the same sandbox,
// kept files and sync-back a run on any task gets. An exported scenario,
// run against the fake sandbox and a real runner from the external test
// package.

import (
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
)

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

// ScenarioSubjectRunFiles: two tasks about two people give one run each,
// and each run's sandbox holds that person's files only. Maya's files
// are not in Omar's run by index, read, glob or write; her own run has
// them.
func ScenarioSubjectRunFiles(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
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

	w.subjectTask("Look after Maya", a.UserID, w.maya)
	w.subjectTask("Look after Omar", a.UserID, w.omar)
	finish := callTool(toolFinishTaskRun, map[string]any{"summary": "Looked after.", "outcome": OutcomeDone})
	w.routeScripts(
		scriptFor{needle: "Omar-Outsider", steps: []anthropic.Response{
			callTool(toolReadFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/prefs.md"}),
			callTool(toolGlob, map[string]any{"pattern": "keep/**"}),
			callTool(toolWriteFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/planted.md", "content": "from Omar's run"}),
			callTool(toolWriteFile, map[string]any{"path": "keep/agent/users/Omar-Outsider/note.md", "content": "prefers lager"}),
			finish,
		}},
		scriptFor{needle: "On behalf of: Maya Marketing", steps: []anthropic.Response{
			callTool(toolReadFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/prefs.md"}),
			finish,
		}},
	)
	w.drain()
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
		t.Error("Maya's second run should list her file")
	}
	if got := lastToolResult(t, maya[1]); !strings.Contains(got, "likes IPA") {
		t.Errorf("Maya's second run read %q", got)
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
		t.Errorf("sandbox sessions: %d opened by the two runs, %d live; want one per person, closed", got, sut.Live())
	}
}
