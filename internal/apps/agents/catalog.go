package agents

// The tool catalog: which tools an agent can be granted, and what each one
// can reach. Only a tool with a declared effect is grantable, so a tool
// nobody has classified can't be handed to an agent by accident.

import (
	"maps"
	"slices"
	"sort"
	"sync"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// Tool names the run path refers to directly.
const (
	toolFinishTaskRun = "finish_task_run"
	toolReplyInThread = "reply_in_thread"
)

// registryOnlyEffects classifies the tools registered straight on the
// agent registry (internal/tools), which have no ToolMeta to carry an
// effect.
//
// reply_in_thread is internal because in an agent run it can only post
// where the run path points it: the thread the task was asked in, or
// failing that the home channel an admin set on the agent
// (replyTargetFor). The run path enables it only when there is such a
// place. It is never granted: see EffectiveTools.
var registryOnlyEffects = map[string]services.ToolEffect{
	toolReplyInThread: services.EffectInternal,
	"post_to_channel": services.EffectExternal,
	"dm_user":         services.EffectExternal,
	// The model picks the URL, so a fetch can carry anything the agent has
	// read out of Kit in its query string.
	"web_fetch": services.EffectExternal,
}

// neverGrantable are classified tools an admin can't put in agent_tools:
// the run path decides when they apply.
var neverGrantable = map[string]bool{
	toolReplyInThread: true,
	toolFinishTaskRun: true,
}

var (
	catalogOnce sync.Once
	catalog     map[string]services.ToolEffect
	byGrant     = map[string]bool{}
)

// toolEffects returns every classified tool and its effect. Built once:
// the set of tools is fixed when the binary starts.
func toolEffects() map[string]services.ToolEffect {
	catalogOnce.Do(func() {
		c := map[string]services.ToolEffect{}
		add := func(metas []services.ToolMeta) {
			for _, m := range metas {
				if m.Effect != "" {
					c[m.Name] = m.Effect
				}
				if m.AgentByGrant {
					byGrant[m.Name] = true
				}
			}
		}
		add(services.SkillTools)
		add(services.MemoryTools)
		add(services.UserTools)
		add(services.RuleTools)
		add(services.RoleTools)
		add(services.JobTools)
		add(services.SessionTools)
		add(services.TenantTools)
		add(services.FileTools)
		add(services.ScriptTools)
		add(workspaceTools)
		add(subagentTools)
		for _, a := range apps.All() {
			add(a.ToolMetas())
		}
		maps.Copy(c, registryOnlyEffects)
		catalog = c
	})
	return catalog
}

// grantRevealsData reports whether a tool is an AgentByGrant one: it shows
// admin-only data, so granting it comes with a warning.
func grantRevealsData(name string) bool {
	toolEffects()
	return byGrant[name]
}

// ToolEffect returns a tool's effect, and false for an unclassified tool.
func ToolEffect(name string) (services.ToolEffect, bool) {
	e, ok := toolEffects()[name]
	return e, ok
}

// GrantableTool is one row of the tool picker.
type GrantableTool struct {
	Name   string
	Effect services.ToolEffect
}

// GrantableTools lists the tools an agent can be granted, by name.
func GrantableTools() []GrantableTool {
	var out []GrantableTool
	for name, effect := range toolEffects() {
		if neverGrantable[name] || models.InfrastructureTools[name] {
			continue
		}
		out = append(out, GrantableTool{Name: name, Effect: effect})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// isGrantable reports whether name may be written to agent_tools.
func isGrantable(name string) bool {
	if neverGrantable[name] || models.InfrastructureTools[name] {
		return false
	}
	_, ok := ToolEffect(name)
	return ok
}

// alwaysTools are what every agent run can call without a grant: reading
// a skill, opening a memory its prompt index lists (the index is in every
// run, and is only names; the SQL behind get_memory keeps it to the run's
// own scopes), and ending the run. Deliberately not models.InfrastructureTools,
// which also holds resolve_decision and revise_decision_option: those are
// how a person signs off, and an agent holding them could rewrite or
// answer someone else's approval card.
var alwaysTools = []string{"load_skill", "load_skill_file", "get_memory", toolFinishTaskRun}

// effectiveTools is what an agent with these grants may call in a run:
// the grants plus alwaysTools.
func effectiveTools(granted []string) []string {
	out := slices.Clone(granted)
	out = append(out, alwaysTools...)
	slices.Sort(out)
	return slices.Compact(out)
}

// compilePolicy turns an agent's grants into the job policy that the tool
// registry already enforces: nothing outside the effective set, and an
// approval card in front of every granted tool that leaves Kit.
// withThreadReply adds reply_in_thread for a run that has somewhere in
// Slack to reply.
func compilePolicy(granted []string, withThreadReply bool) *models.Policy {
	allowed := effectiveTools(granted)
	if withThreadReply {
		allowed = append(allowed, toolReplyInThread)
		slices.Sort(allowed)
	}
	p := &models.Policy{AllowedTools: &allowed}
	for _, name := range granted {
		if effect, ok := ToolEffect(name); ok && effect == services.EffectExternal {
			p.ForceGate = append(p.ForceGate, name)
		}
	}
	slices.Sort(p.ForceGate)
	return p
}
