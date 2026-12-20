package agents

import (
	"regexp"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/skills"
	"github.com/mrdon/kit/internal/skills/builtins"
	"github.com/mrdon/kit/internal/tools"
)

// The kit-review skill ships with Kit, and every tool it names exists on
// both surfaces: over MCP and in Kit's own loop for an admin.
func TestKitReviewSkill_LoadsAndItsToolsExistOnBothSurfaces(t *testing.T) {
	w := newWorld(t)
	raw, err := builtins.FS.ReadFile("kit-review/SKILL.md")
	if err != nil {
		t.Fatalf("the kit-review skill is not embedded: %v", err)
	}
	body := string(raw)
	if !strings.HasPrefix(body, "---\nname: kit-review\ndescription: ") {
		t.Fatalf("kit-review front matter: %.120s", body)
	}
	// It loads the way any built-in skill does, for an admin.
	skillSvc := &services.SkillService{}
	loaded, err := skillSvc.LoadByName(w.admin, "kit-review")
	if err != nil || !strings.Contains(loaded.Content, "# Reviewing an agent") {
		t.Fatalf("loading kit-review: %v %+v", err, loaded)
	}
	if _, err := skillSvc.LoadByName(w.maya, "kit-review"); err == nil {
		t.Error("a member loaded the admin-only kit-review skill")
	}
	if b := skills.GetBuiltin("kit-review"); b == nil || !b.AdminOnly || b.Description == "" {
		t.Errorf("kit-review should be a described, admin-only built-in: %+v", b)
	}

	named := map[string]bool{}
	for _, m := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(body, -1) {
		if strings.Contains(m[1], "_") {
			named[m[1]] = true
		}
	}
	notTools := map[string]bool{ // arguments the skill names
		"show_grantable": true, "task_id": true, "run_id": true, "max_turns_per_run": true,
		"max_runs_per_task": true, "daily_budget_usd": true,
	}
	mcpTools := map[string]bool{}
	for _, tool := range instance.RegisterMCPTools(w.pool, nil) {
		mcpTools[tool.Tool.Name] = true
	}
	loopTools := tools.NewRegistry(w.ctx, w.admin, true).Policies()
	metas := map[string]services.ToolMeta{}
	for _, m := range agentTools {
		metas[m.Name] = m
	}
	checked := 0
	for name := range named {
		if notTools[name] {
			continue
		}
		checked++
		if !mcpTools[name] {
			t.Errorf("kit-review names %s, which is not an MCP tool", name)
		}
		if _, ok := loopTools[name]; !ok {
			t.Errorf("kit-review names %s, which Kit's own loop does not offer an admin", name)
		}
		if _, ok := metas[name]; !ok {
			t.Errorf("kit-review names %s, which has no shared metadata", name)
		}
	}
	for _, must := range []string{"list_agents", "list_agent_runs", "get_agent_run", toolSignals, toolConfigHistory, toolRestoreConfig, toolAgentReview} {
		if !named[must] {
			t.Errorf("kit-review should name %s", must)
		}
	}
	if checked < 10 {
		t.Errorf("only %d tool names found in the skill", checked)
	}
}
