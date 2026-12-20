package services

// JobTools defines the shared tool metadata for job operations.
var JobTools = []ToolMeta{
	{Name: "create_job", Description: "Schedule a recurring or one-time job. Kit runs the description through the full agent at the scheduled time. To run a specific skill instead of a free-form prompt, pass skill_name — the scheduled agent will load and execute that skill. For non-trivial jobs — especially those needing argument pinning, tool allow-lists, or forced approval gates — load the `creating-jobs` builtin skill before calling. To run an approved library script on a schedule instead, with no model involved, pass script (with script_args and output); skill_name and policy do not apply to it. A script job is never created by this call alone: it files a card for the caller to confirm, since the script will then run unattended.", Schema: propsReq(map[string]any{
		"description":  field("string", "Short human-readable label for the job. When skill_name is omitted, this text is also the agent prompt."),
		"skill_name":   field("string", "Slug name of the skill to load and execute at fire time (e.g. 'daily-standup'). Omit to run description as a free-form prompt."),
		"cron_expr":    field("string", "Cron expression for recurring jobs: minute hour day-of-month month day-of-week"),
		"run_at":       field("string", "ISO 8601 datetime for one-time jobs (e.g. '2026-04-05T21:20:00'). Use this OR cron_expr, not both."),
		"channel_id":   field("string", "Slack channel ID where output should be posted"),
		"scope":        field("string", "Scope: 'user' (default), 'tenant' (admin only), or a role name"),
		"policy":       policyField(),
		"script":       field("string", scriptJobDesc),
		"script_id":    field("string", "The library script's UUID, instead of script."),
		"script_scope": field("string", "Which scope the script is in when its name is ambiguous: tenant, builtin or a role name."),
		"script_args":  map[string]any{"type": "object", "description": "Arguments for the scheduled script, checked against its input schema now and again at each run."},
		"output":       scriptOutputField(),
	}, "description")},
	{Name: "list_jobs", Description: "List scheduled jobs visible to the current user.", Schema: props(map[string]any{
		"include_system": field("boolean", "Admins only: also list Kit's own infrastructure jobs (calendar syncs, sweeps, profile sync). Defaults to false — these are plumbing and would otherwise bury the jobs people created."),
	})},
	{Name: "update_job", Description: "Update or delete a scheduled job. Provide description to change it, skill_name to change which skill runs (empty string to clear and fall back to the description prompt), policy to replace its capability manifest, cron_expr to change when a recurring job runs (this also restarts a job that was stopped because its schedule could not be read), or set delete=true to remove the job. For a script job, script_args and output change what it runs with and where its output goes; only the job's owner may, and the change files a card for them to confirm first. See the `creating-jobs` skill for policy shape.", Schema: propsReq(map[string]any{
		"id":          field("string", "The job UUID"),
		"description": field("string", "New job description (optional)"),
		"skill_name":  field("string", "New skill slug to run, or empty string to clear (optional)"),
		"policy":      policyField(),
		"script_args": map[string]any{"type": "object", "description": "For a script job: new arguments for the script. Only the job's owner may change them."},
		"cron_expr":   field("string", "New cron expression for a recurring job, in the job's own timezone (optional)"),
		"output":      scriptOutputField(),
		"delete":      field("boolean", "Set to true to delete the job (optional)"),
	}, "id")},
}
