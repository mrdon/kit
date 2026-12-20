package agents

import "github.com/mrdon/kit/internal/services"

const agentRefDesc = "The agent's name or UUID."

// agentTools is the shared metadata for both tool surfaces. Managing
// agents is admin-only. Three tools are for everyone: list_agents (which
// shows a non-admin only the agents they may hand work to, by name and one
// line), handoff, and finish_task_run, which is how an agent ends its own
// run.
var agentTools = []services.ToolMeta{
	{
		Name: "list_agents",
		Description: "List this workspace's agents: named AI teammates that work tasks assigned to them. " +
			"Admins see every agent with its roles, tools and model. Everyone else sees the agents they can hand work to " +
			"(the ones sharing one of their roles), by name and what each is for. " +
			"To give an agent work, use handoff, or create_task with assignee set to the agent's name in a role you share with it.",
		Schema: services.Props(map[string]any{}),
	},
	{
		Name: toolHandoff,
		Description: "Hand work to one of this workspace's agents: named AI teammates with one job each (a copywriter, an inbox triager). " +
			"Use it when someone asks for something an agent is for, or names an agent. " +
			"It creates one task per deliverable, assigned to the agent, and the agent starts on each at once, side by side: " +
			"\"two posts\" is two tasks, not one. Give each task a title that stands on its own and a description with everything " +
			"the agent needs (the event, the date, the tone asked for): the agent sees only its task, not this conversation. " +
			handoffFidelity + " " +
			"If the request is too vague to write the tasks, ask the person first. " +
			"When the request came from a Slack thread, the agent replies there itself. list_agents shows who you can hand work to.",
		Schema: services.PropsReq(map[string]any{
			"agent": services.Field("string", "The agent's name."),
			"tasks": map[string]any{
				"type":        "array",
				"minItems":    1,
				"description": "One task per deliverable.",
				"items": services.PropsReq(map[string]any{
					"title":       services.Field("string", "What to produce, in a line."),
					"description": services.Field("string", "Everything the person said about it, in their specifics, and nothing they didn't say."),
					"due_date":    services.Field("string", "Optional due date, YYYY-MM-DD."),
					"priority":    services.Field("string", "Optional task priority."),
				}, "title"),
			},
			"role_scope": services.Field("string", "Optional: the role that should own the tasks. Defaults to a role you share with the agent."),
		}, "agent", "tasks"),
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
			"name":              services.Field("string", "Display name, unique among agents (e.g. \"Promo Writer\"). Not \"Kit\", \"Slackbot\" or a person's name: it is what the agent posts under in Slack."),
			"description":       services.Field("string", "The charter: what the agent is for and how it should work. This is its standing instruction on every run."),
			"model":             services.Field("string", "Model as provider:model. Tiers: anthropic:haiku, anthropic:sonnet (default), anthropic:opus. A literal model ID also works."),
			"icon_emoji":        services.Field("string", "Optional emoji shown beside its name, e.g. :memo:."),
			"home_channel":      services.Field("string", "Optional Slack channel ID (C… or G…) the agent may post in when its task was not asked for in a Slack thread. Its first post starts a thread there. Leave unset and it only ever replies in the thread it was asked in; otherwise it speaks through the task."),
			"max_turns_per_run": services.Field("integer", "Model round trips allowed in one run (default 20)."),
			"max_runs_per_task": services.Field("integer", "Runs allowed on one task before it stops and blocks the task (default 5)."),
			"daily_budget_usd":  services.Field("number", "Estimated spend allowed per day before new runs are refused (default 5)."),
		}, "name", "description"),
		AdminOnly: true,
	},
	{
		Name:        "update_agent",
		Description: "Change an agent's name, charter, model, limits or home channel, or turn it off and on (enabled). Only the fields you pass change.",
		Schema: services.PropsReq(map[string]any{
			"agent":             services.Field("string", agentRefDesc),
			"name":              services.Field("string", "New display name."),
			"description":       services.Field("string", "New charter. Replaces the old one."),
			"model":             services.Field("string", "New model, as provider:model."),
			"icon_emoji":        services.Field("string", "New emoji."),
			"home_channel":      services.Field("string", "Slack channel ID (C… or G…) the agent may post in when its task was not asked for in a Slack thread; an empty string clears it. Kit must be a member of the channel."),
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
		Name: "list_agent_runs",
		Description: "List recent agent runs, newest first: status, what triggered each, cost, and the task it was for. " +
			"Admins see every run, without the summary of a run that was about one person. Anyone else sees only the runs that were about them (a scheduled run over their own mailbox, say).",
		Schema: services.Props(map[string]any{
			"agent":   services.Field("string", "Only this agent's runs (name or UUID). Omit for all agents."),
			"task_id": services.Field("string", "Only the runs on this task (its UUID)."),
			"limit":   services.Field("integer", "How many to show (default 20, max 100)."),
		}),
	},
	{
		Name: "get_agent_run",
		Description: "Show one agent run: status, cost, summary or error, and the transcript of what it did. " +
			"A run that was about one person read that person's own data, so only they can open its transcript: " +
			"an admin sees its status, cost and token counts, not its summary. Anyone can open a run that was about themself.",
		Schema: services.PropsReq(map[string]any{
			"run_id": services.Field("string", "The run's UUID, from list_agent_runs."),
		}, "run_id"),
	},
	{
		Name: toolFinishTaskRun,
		Description: "End your run on the task you are working. Call it exactly once, last, in a turn of its own " +
			"after you have seen the results of your other calls: sent alongside a call that fails, it is not run. " +
			"Writes your summary as a comment on the task, then closes it (done), blocks it for a person (blocked), " +
			"or hands it to someone else (reassign). The summary may only claim what a tool result confirmed.",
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

// handoffFidelity is the rule for writing a handed-off task, in the
// handoff tool's description on both surfaces (the name-prefix prompt,
// prompts/system_direct_handoff.tmpl, says the same). Without it Kit's
// loop "improved" requests on the way through: it added conditions nobody
// asked for ("use only confirmed facts, leave placeholders") and turned
// "Saturday" into a date, and the drafts came back as placeholder shells.
const handoffFidelity = "Copy the person's specifics across as they gave them. " +
	"Don't add requirements, cautions or conditions they didn't state, and don't tell the agent how to do its job. " +
	"Quote an ambiguous date in their words (\"Saturday\", \"next week\") rather than resolving it to a date yourself."
