package agents

import "github.com/mrdon/kit/internal/services"

const agentRefDesc = "The agent's name or UUID."

// agentTools is the shared metadata for both tool surfaces. Everything is
// admin-only except finish_task_run, which is how an agent ends its own
// run.
var agentTools = []services.ToolMeta{
	{
		Name:        "list_agents",
		Description: "List this workspace's agents: named AI teammates that work tasks assigned to them, each with its own charter, roles and tools.",
		Schema:      services.Props(map[string]any{}),
		AdminOnly:   true,
	},
	{
		Name:        "get_agent",
		Description: "Show one agent in full: charter, model, limits, roles and granted tools. Set show_grantable to also list every tool that could be granted.",
		Schema: services.PropsReq(map[string]any{
			"agent":          services.Field("string", agentRefDesc),
			"show_grantable": services.Field("boolean", "Also list the tools that can be granted, grouped by whether they need approval."),
		}, "agent"),
		AdminOnly: true,
	},
	{
		Name: "create_agent",
		Description: "Create an agent. It starts enabled with no roles and no tools, so it can do nothing yet: " +
			"follow with set_agent_roles (which teams' tasks it works) and grant_agent_tool (what it may call). " +
			"People give it work by assigning it a task.",
		Schema: services.PropsReq(map[string]any{
			"name":              services.Field("string", "Display name, unique among agents (e.g. \"Promo Writer\")."),
			"description":       services.Field("string", "The charter: what the agent is for and how it should work. This is its standing instruction on every run."),
			"model":             services.Field("string", "Model as provider:model. Tiers: anthropic:haiku, anthropic:sonnet (default), anthropic:opus. A literal model ID also works."),
			"icon_emoji":        services.Field("string", "Optional emoji shown beside its name, e.g. :memo:."),
			"max_turns_per_run": services.Field("integer", "Model round trips allowed in one run (default 20)."),
			"max_runs_per_task": services.Field("integer", "Runs allowed on one task before it stops and blocks the task (default 5)."),
			"daily_budget_usd":  services.Field("number", "Estimated spend allowed per day before new runs are refused (default 5)."),
		}, "name", "description"),
		AdminOnly: true,
	},
	{
		Name:        "update_agent",
		Description: "Change an agent's name, charter, model, limits, or turn it off and on (enabled). Only the fields you pass change.",
		Schema: services.PropsReq(map[string]any{
			"agent":             services.Field("string", agentRefDesc),
			"name":              services.Field("string", "New display name."),
			"description":       services.Field("string", "New charter. Replaces the old one."),
			"model":             services.Field("string", "New model, as provider:model."),
			"icon_emoji":        services.Field("string", "New emoji."),
			"enabled":           services.Field("boolean", "false stops it taking new work and cancels its pending approval cards; a run waiting on one ends. A run that is mid-turn finishes."),
			"max_turns_per_run": services.Field("integer", "Model round trips allowed in one run."),
			"max_runs_per_task": services.Field("integer", "Runs allowed on one task."),
			"daily_budget_usd":  services.Field("number", "Estimated spend allowed per day."),
		}, "agent"),
		AdminOnly: true,
	},
	{
		Name:        "delete_agent",
		Description: "Retire an agent. Its runs end, its pending approval cards are cancelled, and it loses its roles and tools; what it already wrote stays, and its name can be reused.",
		Schema: services.PropsReq(map[string]any{
			"agent": services.Field("string", agentRefDesc),
		}, "agent"),
		AdminOnly: true,
	},
	{
		Name: "grant_agent_tool",
		Description: "Let an agent call a tool. Only tools classified as read, internal or external can be granted. " +
			"A tool that leaves Kit (external) files an approval card on every call; the rest run without asking.",
		Schema: services.PropsReq(map[string]any{
			"agent": services.Field("string", agentRefDesc),
			"tool":  services.Field("string", "Tool name, e.g. list_events. get_agent with show_grantable lists the choices."),
		}, "agent", "tool"),
		AdminOnly: true,
	},
	{
		Name:        "revoke_agent_tool",
		Description: "Take a tool away from an agent, effective at once: pending approval cards that would call it are cancelled, and a run waiting on one ends.",
		Schema: services.PropsReq(map[string]any{
			"agent": services.Field("string", agentRefDesc),
			"tool":  services.Field("string", "Tool name to revoke."),
		}, "agent", "tool"),
		AdminOnly: true,
	},
	{
		Name: "set_agent_roles",
		Description: "Set the roles an agent works in, replacing its current ones. It can be assigned tasks owned by those roles and sees what those roles see. " +
			"An agent can't be an admin. Everyone, agents included, also has the member role.",
		Schema: services.PropsReq(map[string]any{
			"agent": services.Field("string", agentRefDesc),
			"roles": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Role names. An empty list removes all of them.",
			},
		}, "agent", "roles"),
		AdminOnly: true,
	},
	{
		Name:        "list_agent_runs",
		Description: "List recent agent runs, newest first: status, what triggered each, cost, and the task it was for.",
		Schema: services.Props(map[string]any{
			"agent": services.Field("string", "Only this agent's runs (name or UUID). Omit for all agents."),
			"limit": services.Field("integer", "How many to show (default 20, max 100)."),
		}),
		AdminOnly: true,
	},
	{
		Name:        "get_agent_run",
		Description: "Show one agent run: status, cost, summary or error, and the full transcript of what it did.",
		Schema: services.PropsReq(map[string]any{
			"run_id": services.Field("string", "The run's UUID, from list_agent_runs."),
		}, "run_id"),
		AdminOnly: true,
	},
	{
		Name: toolFinishTaskRun,
		Description: "End your run on the task you are working. Call it exactly once, last. " +
			"Writes your summary as a comment on the task, then closes it (done), blocks it for a person (blocked), " +
			"or hands it to someone else (reassign).",
		Schema: services.PropsReq(map[string]any{
			"summary": services.Field("string", "What you did and what is left, for whoever reads the task next."),
			"outcome": map[string]any{
				"type":        "string",
				"enum":        []string{OutcomeDone, OutcomeBlocked, OutcomeReassign},
				"description": "done closes the task; blocked leaves it for a person and needs you to say what you need; reassign hands it on.",
			},
			"next_assignee": services.Field("string", "Who gets the task when outcome is reassign: a display name or UUID."),
			"files":         fileNotesSchema,
			"run_id":        services.Field("string", "The run to finish. Only needed outside an agent's own run (an admin ending a stuck run)."),
		}, "summary", "outcome"),
		Effect: services.EffectInternal,
	},
}
