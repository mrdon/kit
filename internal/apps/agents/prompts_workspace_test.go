package agents

import (
	"strings"
	"testing"
)

// The kept-file and library-script blocks are one template, included by
// the task-run prompt and the scheduled-run prompt alike: both kinds of
// run are told about the sandbox, shown the kept-file index and shown
// the approved scripts, in the same words.
func TestPrompts_TaskAndScheduledRunsCarryTheSameWorkspaceBlocks(t *testing.T) {
	files := filesPromptData{Show: true, Workspace: true, Index: "keep/agent/KEPT-MARKER.csv  12 B"}
	scripts := scriptsPromptData{Show: true, Workspace: true, Index: `SCRIPT-MARKER "Scores the leads"`}
	block := mustRender("system_agent_workspace.tmpl", map[string]any{"Files": files, "Scripts": scripts})
	for _, want := range []string{"### Your files", "<kept_files>", "KEPT-MARKER", "### Library scripts", "<library_scripts>", "SCRIPT-MARKER"} {
		if !strings.Contains(block, want) {
			t.Fatalf("the workspace block is missing %q:\n%s", want, block)
		}
	}
	prompts := map[string]string{
		"task run": mustRender("system_agent_run.tmpl", map[string]any{
			"Name": "Scout", "Charter": "Score leads.", "Roles": "marketing", "ReplyTo": "",
			"Files": files, "Scripts": scripts,
		}),
		"scheduled run": mustRender("system_agent_cron.tmpl", map[string]any{
			"Name": "Scout", "Charter": "Score leads.", "Roles": "marketing",
			"CanReply": false, "HasSubject": true, "NoExternal": true,
			"Files": files, "Scripts": scripts,
		}),
	}
	for name, p := range prompts {
		if !strings.Contains(p, block) {
			t.Errorf("the %s prompt does not carry the workspace block whole:\n%s", name, p)
		}
		if at := strings.Index(p, "### Finishing"); at < strings.Index(p, "</library_scripts>") {
			t.Errorf("in the %s prompt the workspace block should come before Finishing", name)
		}
	}
	// With neither, both prompts say nothing about them.
	none := map[string]any{
		"Name": "Scout", "Charter": "Score leads.", "Roles": "marketing", "ReplyTo": "",
		"CanReply": false, "HasSubject": false, "NoExternal": false,
		"Files": filesPromptData{}, "Scripts": scriptsPromptData{},
	}
	for _, tmpl := range []string{"system_agent_run.tmpl", "system_agent_cron.tmpl"} {
		if p := mustRender(tmpl, none); strings.Contains(p, "Your files") || strings.Contains(p, "Library scripts") {
			t.Errorf("%s mentions files or scripts for an agent with neither", tmpl)
		}
	}
}
