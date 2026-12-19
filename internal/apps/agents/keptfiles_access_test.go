package agents

// Who sees which kept files, through a run and through the tools.

import (
	"slices"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/services"
)

// fileTool calls a kept-file tool as a person, the way the MCP handler
// and the chat agent's handler both do.
func (w *world) fileTool(c *services.Caller, name string, args map[string]any) (string, error) {
	files := w.svc.work.files
	return files.FileToolCall(w.ctx, files.ActorFor(w.ctx, c, nil), name, args)
}

// An agent's files about one user are loaded only into runs whose subject
// is that user, and outside runs only that user can see them: not other
// people, not admins, not the agent working for somebody else.
func TestKeptFiles_AgentUserFilesBelongToThatSubjectOnly(t *testing.T) {
	w := newWorld(t)
	w.useSandbox(&stubSandbox{})
	a := w.agent("Concierge", toolWriteFile, toolReadFile, "put_kept_file", "list_kept_files", "get_kept_file")

	// A run for Maya keeps two files about her: one through the
	// workspace, one through the tool.
	w.subjectTask("Remember what Maya likes", a.UserID, w.maya)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/prefs.md", "content": "likes IPA"}),
		callTool("put_kept_file", map[string]any{"scope": "agent_user", "path": "orders.md", "content": "two pints", "note": "Maya's usual"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Noted.", "outcome": OutcomeDone}),
	)
	w.runDue()
	if got := w.runs()[0]; got.Status != StatusCompleted {
		t.Fatalf("Maya's run = %s (%q)", got.Status, got.Error)
	}
	kept := w.kept()
	if kept["agent_user:prefs.md"] != "likes IPA" || kept["agent_user:orders.md"] != "two pints" {
		t.Fatalf("kept = %v, want both files in the agent_user scope", kept)
	}
	first := w.llm.calls()[0]
	if !strings.Contains(requestText(t, first), "keep/agent/users/Maya-Marketing/") {
		t.Error("a run with a subject should be told where that subject's files go")
	}

	// A run for Omar is shown none of it, by index, tool or workspace.
	w.subjectTask("Help Omar", a.UserID, w.omar)
	n := len(w.llm.calls())
	w.llm.script(
		callTool("list_kept_files", map[string]any{}),
		callTool("get_kept_file", map[string]any{"scope": "agent_user", "user": "Maya Marketing", "path": "prefs.md"}),
		callTool(toolReadFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/prefs.md"}),
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/planted.md", "content": "from Omar's run"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Helped.", "outcome": OutcomeDone}),
	)
	w.runDue()
	calls := w.llm.calls()[n:]
	if len(calls) != 5 {
		t.Fatalf("model calls in Omar's run = %d, want 5", len(calls))
	}
	if p := requestText(t, calls[0]); strings.Contains(p, "prefs.md") || strings.Contains(p, "orders.md") {
		t.Error("Omar's run was shown Maya's files in its index")
	}
	if got := lastToolResult(t, calls[1]); strings.Contains(got, "prefs.md") || strings.Contains(got, "orders.md") {
		t.Errorf("list_kept_files in Omar's run listed Maya's files: %s", got)
	}
	if got := lastToolResult(t, calls[2]); !strings.HasPrefix(got, "Error") || strings.Contains(got, "likes IPA") {
		t.Errorf("get_kept_file reached Maya's file from Omar's run: %s", got)
	}
	if got := lastToolResult(t, calls[3]); !strings.Contains(got, "no such file") {
		t.Errorf("Maya's file was loaded into Omar's sandbox: %s", got)
	}
	if got := lastToolResult(t, calls[4]); !strings.Contains(got, "will NOT be kept") {
		t.Errorf("writing into another subject's folder should warn it won't be kept: %s", got)
	}
	if _, planted := w.kept()["agent_user:planted.md"]; planted || len(w.kept()) != 2 {
		t.Errorf("Omar's run wrote into Maya's files: %v", keys(w.kept()))
	}

	// The next run for Maya has them again.
	w.subjectTask("Order for Maya", a.UserID, w.maya)
	n = len(w.llm.calls())
	w.llm.script(
		callTool(toolReadFile, map[string]any{"path": "keep/agent/users/Maya-Marketing/prefs.md"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Ordered.", "outcome": OutcomeDone}),
	)
	w.runDue()
	calls = w.llm.calls()[n:]
	if p := requestText(t, calls[0]); !strings.Contains(p, "keep/agent/users/Maya-Marketing/prefs.md") || !strings.Contains(p, "Maya's usual") {
		t.Error("Maya's next run should list her files, with their notes")
	}
	if got := lastToolResult(t, calls[1]); !strings.Contains(got, "likes IPA") {
		t.Errorf("Maya's next run read %q", got)
	}

	// Outside runs: Maya sees them; Omar and the admin do not.
	for _, tc := range []struct {
		who  string
		c    *services.Caller
		sees bool
	}{{"Maya", w.maya, true}, {"Omar", w.omar, false}, {"the admin", w.admin, false}} {
		out, err := w.fileTool(tc.c, "list_kept_files", map[string]any{})
		if err != nil {
			t.Fatalf("%s listing: %v", tc.who, err)
		}
		if strings.Contains(out, "prefs.md") != tc.sees {
			t.Errorf("%s sees Maya's files = %v, want %v:\n%s", tc.who, !tc.sees, tc.sees, out)
		}
		_, err = w.fileTool(tc.c, "get_kept_file", map[string]any{
			"scope": "agent_user", "agent": "Concierge", "user": "Maya Marketing", "path": "prefs.md",
		})
		if (err == nil) != tc.sees {
			t.Errorf("%s reading Maya's file: err = %v, want allowed = %v", tc.who, err, tc.sees)
		}
	}
}

// The kept-file tools are granted like any other; the workspace tools
// exist only in an agent's run and are not on the MCP surface.
func TestWorkspaceTools_OnlyInAgentRunsAndClassifiedInternal(t *testing.T) {
	w := newWorld(t)
	w.useSandbox(&stubSandbox{})
	effects := toolEffects()
	for _, name := range []string{toolBash, toolReadFile, toolWriteFile, toolEditFile, toolGlob, "put_kept_file", "delete_kept_file"} {
		if effects[name] != services.EffectInternal {
			t.Errorf("%s effect = %q, want internal", name, effects[name])
		}
	}
	for _, name := range []string{"list_kept_files", "get_kept_file", "get_file_history"} {
		if effects[name] != services.EffectRead {
			t.Errorf("%s effect = %q, want read", name, effects[name])
		}
	}
	for _, tool := range instance.RegisterMCPTools(w.pool, nil) {
		if isWorkspaceTool(tool.Tool.Name) {
			t.Errorf("%s is on the MCP surface; workspace tools exist only inside an agent run", tool.Tool.Name)
		}
	}

	// An agent granted only bash is offered bash and none of the others.
	a := w.agent("Shell Only", toolBash)
	w.assign("Run something", a.UserID)
	w.llm.script(
		callTool(toolBash, map[string]any{"command": "true"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Ran.", "outcome": OutcomeDone}),
	)
	w.runDue()
	got := offered(w.llm.calls()[0])
	if !slices.Contains(got, toolBash) || slices.Contains(got, toolWriteFile) || slices.Contains(got, "put_kept_file") {
		t.Errorf("offered = %v, want bash and neither write_file nor put_kept_file", got)
	}
	if len(w.pendingCards()) != 0 || w.onlyRun().Status != StatusCompleted {
		t.Errorf("a workspace tool must never ask for approval; run = %s, cards = %d", w.onlyRun().Status, len(w.pendingCards()))
	}

	// An agent with no workspace or kept-file tool is told nothing about files.
	b := w.agent("Plain Agent")
	w.assign("Just talk", b.UserID)
	n := len(w.llm.calls())
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Talked.", "outcome": OutcomeDone}))
	w.runDue()
	if p := requestText(t, w.llm.calls()[n]); strings.Contains(p, "Your files") {
		t.Error("an agent with no file tools should not get the files section")
	}
}
