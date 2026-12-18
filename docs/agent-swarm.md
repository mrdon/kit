# Agent swarm — named, single-job agents that hand work off through Kit tasks

Status: **proposed**, 2026-12-18. Hand-off doc: nothing here is built yet. Written after
a design session; code references were checked against `main` at `651d554`.

## Why

One agent doing everything gets worse at all of it (context rot). The pattern that
works is several **named agents with one job each**, passing work through a shared
queue, with a human approving at the edges. In the off-the-shelf versions (Claude Code
on a VPS + tmux + a `handoff.md` file + a chat bot per agent), the operator ends up
restarting sessions by hand, nudging every handoff, and getting no memory and no
schedules. Kit already has the hard parts: an always-on service, a scheduler, tasks,
memories, skills, decision cards that pause and resume, and Slack. What's missing is
the agents themselves and the handoff trigger.

Mapping:

- `handoff.md` → **Kit tasks**: role-owned, with status, comments as the handoff log, and an assignee.
- Telegram bot per agent → **one Kit Slack bot**, posting as each agent (persona).
- `CLAUDE.md` per agent → an **agent profile**: name, charter, tools, default model, roles.
- "Check your own work" → a second agent reviews, and a **decision card** gets the human approval.
- Remote-controlling a long-running session → a **human-driven Claude Code review** over Kit's MCP (section 9).

Example agents for a small brewery: staff scheduler, event manager, marketing manager,
copywriter, ideator, inventory tracker, inbox triage, compliance/filings clerk, private
events coordinator, AP clerk. Most map onto apps Kit already has (`events`, `posters`,
`menu`, `cogs`, `squaresales`, `squareshifts`, `email`, `calendar`). An agent is
mostly **an app's tools plus a role, a charter and a trigger**.

## Decisions already made

- **Agents are Kit users.** Each is a `users` row with `is_agent`, plus an
  `agent_profiles` row. Role membership (`user_roles`) gives the data scope, so
  `BuildSystemPrompt`'s role filtering works unchanged and `assignee_user_id` on tasks
  works unchanged. The agent runs **as itself**, limited to its roles and tool list.
- **One role list**: the roles an agent is exposed to are both who can use or assign
  to it and what it can see.
- **One Slack identity, with personas.** Use the Kit bot plus
  `chat:write.customize` (username + icon). No Slack account per agent: that raises a
  terms question, needs an email and token per agent, costs a seat on paid workspaces,
  and lets agent posts slip past the `bot_id` loop filter.
- **The gateway is Kit.** Users ask Kit, and a cheap router decides who (section 5).
  The router picks the **agent**; the agent's **profile picks the model**.
- **Tasks are the only bus.** Agents are woken by task assignment, never by another
  agent's Slack message. Slack is where people see the work: a handoff post appears in
  the role channel, and thread replies become task comments.
- **No long-lived agent context, no compaction.** Each run is a fresh session that
  loads charter + role context + task + comment log + memories. Every run ends with a
  summary comment (done / left / who's next). The comment log *is* the compaction.
- **Parallel runs.** Each task gets its own session; two copywriter tasks run at the
  same time. The agent lane gets a capped concurrency (section 3).
- **Models.** `default_model` is a `provider:model` string. Only Anthropic is
  implemented, behind a small `Provider` interface so others can plug in later.
- **Default human touchpoints:** decision cards and Slack messages.
- **Per-tenant Anthropic API key**, for cost tracking and allocation (section 1b).

## Research conclusions (so they don't get re-litigated)

- **Kit can't run on a Claude subscription.** Anthropic's Claude Code legal docs
  require API keys for products and the Agent SDK, and forbid routing Pro/Max
  credentials "on behalf of their users". The 2026 "walk-back" for third-party harnesses
  added metered API credits, not flat-rate use. Max/Ultra/Team plans do include monthly
  API credits ($100/$200/up to $500), claimable for a Console org under claude.ai →
  Settings → Billing.
  - <https://code.claude.com/docs/en/legal-and-compliance>
  - <https://platform.claude.com/docs/en/about-claude/api-credits-for-subscribers>
- **Allowed:** a human running unmodified Claude Code on their own subscription
  against Kit's MCP. That is the basis for section 9.
- **Hermes / OpenClaw**: neither replaces nor embeds Kit. They are single-operator
  tools, OpenClaw has a poor security record, and Kit's value is multi-user role
  scoping, tenant isolation and its domain apps. Ideas worth borrowing: binding
  channels to agents, a per-agent "soul" file (= our charter), and self-improving
  skills (here: proposed skill edits approved on a decision card).
- **Cheaper models**: open-ended agents with many tools will need Sonnet or Opus, so
  model choice per agent matters. Choosing models is out of scope here: keep the
  provider pluggable. Reduce cost structurally:
  - mechanical triggers in code, not LLM runs
  - per-agent tool lists under ~30 tools
  - Batch API for cron agents
  - a dollar budget per agent
- **Code execution**: a `builder` app (Monty Python subset in WASM, 21 meta-tools)
  existed from April to September 2026 and was retired in `546c521`. It was 21k lines
  for one app, and its scheduled runs failed 19 times in a row unnoticed. Lessons:
  - few tools
  - a real language or a well-supported one
  - loud failures
  - "run a calculation", not an app platform

## Build order

0 → 1 → 1b → 2 → 3 (create agents over MCP first) → 4 → 5 → 7 → 6 (console) → 8 → 9,
then the optional email hook. **Demo target:** create a Copywriter agent, then ask Kit
in Slack for two posts. Two tasks run in parallel, the posts appear as "Copywriter ✍️",
a decision card asks for approval, and the runs show in the audit log.

## 0. Standing instructions (build first; helps all of Kit)

"Stop doing this" and "when X happens, do Y" must be stored once and applied every
time.

- **Today:**
  - `create_rule` is admin-only and its description ("Create a behavioral rule for
    Kit.") never tells the model to use it for corrections, so corrections become
    memories.
  - Only the **5 newest** memories reach the prompt (`internal/services/context.go:56`).
  - Rules are a flat, unconditional list with no source and no expiry.
- **Extend `rules` into instructions** (additive columns):
  - `kind`: always, never, or when-X-do-Y
  - `applies_to` tags: app, tool, job, agent, or a source such as email
  - `source_session_id`, `created_by`, `expires_at`, `superseded_by`
  - counts of how often each instruction was applied and how often it was violated
- **Capture**: the router detects corrective intent ("stop", "don't", "always",
  "whenever", "next time"). Kit restates the instruction and asks its scope: me, this
  role, this agent, or everyone, optionally until a date.
  - Personal or role scope saves immediately.
  - Tenant-wide scope goes to a decision card for an admin.
  - A contradiction with an existing instruction asks whether to replace it.
  - Relax `AdminOnly` for user and role scope.
- **Retrieval by tag, not similarity.**
  - When the prompt is built, include every instruction tagged with the current
    agent, role, job or app.
  - Just before a tagged tool is called, add that tool's instructions.
  - Similarity search is only a backup for untagged instructions.
- **Compile to code where possible.** A mechanically checkable instruction becomes a
  filter, a pinned argument (`Policy.PinnedArgs`) or a gate. Kit proposes the
  conversion.
- **Check after a run**: a cheap model checks agent output against the instructions
  that apply, before it is posted or turned into a decision. Violations go to the audit
  log; repeat offenders are flagged for rewording or conversion to code.
- **Visibility**: "what are my standing instructions for X?" lists them with their
  source. A monthly card shows stale instructions and ones that never match.
- **Memories stay facts.** Retrieve them by relevance (full-text search now, pgvector
  later), not recency.

### 0a. First compiled case: email ignore rules

- **The problem today:**
  - Email intake prevents duplicate tasks only per email UID, so every new reminder
    about something already handled becomes a new task.
  - Group aliases deliver duplicate copies.
- **New `suppressions` table** (tenant, role or agent scope):
  - match: source, sender/domain, subject pattern, thread
  - action: ignore or digest-only
  - a reason, an optional expiry, `created_by`, a hit count and the last time it matched
- **Applied in code before the LLM sees the mail**, along with deduping by Message-ID.
  The intake briefing reports "N ignored (…)" so nothing vanishes unseen.
- **Teach it once**: cancelling a task with a reason (cancel needs a reason field;
  today `TaskService.Cancel` has none, `internal/apps/task/service.go:376`), or "ignore
  these" in Slack, proposes a rule on a decision card. Scope: thread, sender, or
  subject, optionally until a date.
- Default scope is **tenant-wide**, since most noise arrives through shared aliases.
  *Confirm with Don.*
- Tools on both surfaces: list, create, update and delete suppressions.

## 1. Data model (additive migration, next free number)

- `users.is_agent BOOLEAN NOT NULL DEFAULT false`. `users.slack_user_id` is NOT NULL
  (`001_initial_schema.sql:18`), so agents get a synthetic `agent:<uuid>`. Set
  `display_name`/`timezone` when the agent is created so `hydrateUser`
  (`internal/models/user.go:55`) never calls Slack for it.
- `agent_profiles`:
  - `tenant_id`, `user_id` (PK, FK users, ON DELETE CASCADE)
  - `description` (the charter), `default_model` (default `anthropic:sonnet`),
    `icon_emoji`, `enabled`
  - `daily_budget_usd`, `max_runs_per_task`
  - `created_by`, timestamps
  - The name is `users.display_name`, unique among the tenant's agents.
- `agent_tools(tenant_id, agent_user_id, tool_name, granted_by, created_at)`.
- `agent_global_tools(tenant_id, tool_name, …)`.
- `agent_runs` is the audit index:
  - `tenant_id`, `agent_user_id`, `task_id` (ON DELETE SET NULL), `job_id`,
    `session_id`
  - `trigger`, `requested_by`, `model`
  - `status`: queued, running, waiting_decision, completed, failed,
    skipped_budget or skipped_hops
  - tokens (in, out, cache read, cache write) and `cost_usd`
  - `key_source`, `key_suffix`
  - `summary`, `error`, timestamps
  - Unique partial index: one live run per task.
  - The transcript stays in `session_events`. Sessions need no `agent_id`:
    `sessions.user_id` is the agent user and `actor_kind`/`actor_label` exist
    (`112_session_actor.sql`).
- `app_tasks.origin_slack_channel`, `origin_slack_thread_ts`: where the agent replies.
- `JobTypeAgentTask` in `internal/models/job.go`, excluded from `ListAllJobs` (`:260`)
  and `ListJobsForContext` (`:238`).

## 1b. Per-tenant Anthropic API key

- **Storage**: reuse the integrations framework, which already handles tenant scope,
  encryption on submit, an admin-only signed setup page and console routes. Register
  `TypeSpec{Provider:"anthropic", AuthType:"api_key", Scope: ScopeTenant}`
  (`internal/apps/integrations/types.go:35,85`). Keep `key_suffix` in the non-secret
  config. No migration. (The vault won't work here: it is end-to-end encrypted, so the
  server can't read it.)
- **Validation**: add a `TypeSpec.Validate` hook in `handleSetupPost`
  (`internal/apps/integrations/web.go:124`).
  - Require the `sk-ant-api` prefix.
  - Reject `sk-ant-oat…` (subscription OAuth) with a message citing Anthropic's terms.
  - Test the key with `GET /v1/models` (`internal/anthropic/latest.go:105`).
  - Never log the key.
- **Tools** (both surfaces, admin-only):
  - `set_anthropic_key` returns a setup URL; the key never passes through chat.
  - `anthropic_key_status` shows the masked key.
  - `clear_anthropic_key` is `PolicyGate`.
- **Client selection**: `anthropic.WithKey(ctx, …)`. `Client.CreateMessage`
  (`internal/anthropic/client.go:242`) prefers the key on the ctx.
  - New `internal/llmkeys.Stamp(ctx, pool, enc, tenantID)` with a ~60s cache,
    invalidated when the integration is upserted or deleted.
  - Stamp in: `agent.Run`, `Scheduler.dispatchTask`, the MCP caller middleware, the
    console middleware, `HandleSlackEvent`, and the detached goroutines
    (`task/resolutions.go:182`, `task/categorize.go:90`).
  - Audit: posters, menu describe, vision, attachment, gated tools.
  - An unstamped call uses the global key and logs `slog.Warn`.
  - The model resolver stays on the global key.
- **Rate limits per key**: a 429 cools down only that key, and the lane claim skips
  tenants whose key is cooling down.
- **Revoked mid-run**: fail and notify the admins; never fall back to the global key
  silently.

## 2. Agent service; keep agents out of human-only flows

- New app `internal/apps/agents/`: `app.go`, `service.go`, `tools.go`, `agent.go`,
  `mcp.go`, `runner.go`, `router.go`, `prune.go`, `prompts/`.
- `AgentService` (writes are admin-only):
  - Create, Update, Delete (soft), GrantTool, RevokeTool, SetGlobal
  - SetRoles: through `RoleService`; refuses `admin`
  - `EffectiveTools`: direct grants + global tools + `models.InfrastructureTools`,
    each tagged `direct` or `global`
- Every user implicitly has `member` (`internal/models/role.go:248`), so agents see
  member-scoped data. Document this.
- The tool picker comes from `tools.NewRegistry(ctx, adminCaller, true).Definitions()`,
  minus internal and gated-only tools.
- Exclude or label agents in:
  - `syncTenantProfiles` (`internal/scheduler/scheduler.go:189`)
  - the `registryCreator` fallback (`internal/scheduler/registry.go:203`)
  - the roles matrix (show agents with a badge)
  - `find_user`: keep agents, tagged `[agent]`, so tasks resolve to them
  - `dm_user` to an agent: an error telling the caller to assign a task instead
  - events staff mapping
  - card push and briefing-ack counts
  - `CardService.ResolveDecision`: agents can't resolve cards

## 3. Trigger and run path

- **Hook**: `task.OnAssigned`, installed by the agents app (avoids an import cycle).
  - Called from `TaskService.Create` and `Update` when the assignee becomes an agent,
    or when a human comments on an agent's task.
  - The caller must be an admin or in one of the agent's roles, and the task's role
    must be one of the agent's roles.
- **Enqueue**, in one transaction:
  1. Check the agent is enabled.
  2. Hop guard.
  3. Budget guard (dollars spent since local midnight).
  4. Insert the `agent_runs` row.
  5. Insert a run-once `jobs` row (`job_type='agent_task'`, lane `agent`, created by
     the agent, Config holding the run id, task id, thread and effective-tools policy).
  6. Call `scheduler.Kick()`.
  - A refused run is marked `skipped_*`, gets a task comment, the task is blocked, and a
    decision card offers "raise budget / run anyway".
- **Runner**: registered with `scheduler.RegisterJobRunner` and modelled on
  `executeAgentTask` (`internal/scheduler/agent_runner.go:36`).
  - Resume path: when `ResumeSessionID` is set, continue the same session.
  - Otherwise a new session through `CreateAgentSession`, with thread `agentrun-<id>`.
  - `agent.Run` gets the agent user, the persona Slack client, the origin thread,
    `SystemSuffix` from `prompts/system_agent_run.tmpl`, `WidgetAllowedTools` = the
    effective tools, `Job` (so gate cards resume this job), the model, and usage → cost
    (`anthropic.EstimateCost`).
- **Finishing a run**: a `finish_task_run{summary, outcome, next_assignee?}` tool on
  both surfaces, through `AgentService.FinishRun`.
  - It writes the comment, then completes, blocks or reassigns the task. Reassigning
    to another agent is the handoff.
  - Add `RunInput.TerminalOnly` so Slack posts don't end agent runs (today `Terminal`
    does, `internal/tools/registry.go:167,808`).
  - If the run ends without the tool: a fallback comment, and the task is blocked.
  - A gated halt sets `waiting_decision`.
- **Gate cards**: add `ExecContext.GateRoleScopes` from the task's role. Today
  `CreateGateCard` passes no scopes, which makes the card visible to the whole tenant
  (`internal/apps/cards/models.go:209`).
  - In `buildResolveToolExecutor` (`cmd/kit/gated_tools.go:57`), use the agent's
    persona when the origin job is `agent_task`.
- **Concurrency**:
  - `lanePolicies` (`internal/scheduler/lane.go:46`): agent lane at `AGENT_LANE_MAX`
    (default 6).
  - Claim with a per-tenant cap of `AGENT_LANE_PER_TENANT` (default 3).
  - Retry 429/529 in `internal/anthropic/client.go`, honouring `retry-after`, with a
    cooldown checked before claiming.
  - Update the lane comment and the "serialized" wording in CLAUDE.md.
- **Provider**: `agents/provider.go`.
  - `ParseModelRef("anthropic:sonnet")`.
  - The `anthropic` provider maps `haiku`/`sonnet`/`opus` to `anthropic.ModelX()` and
    also accepts literal model IDs.
  - Unknown providers are rejected when the agent is saved.
- **Triggers from code**: app syncs can open deduped tasks (`DedupKey`) assigned to
  agents, e.g. "keg low" or "event in 7 days". Prefer this over LLM cron runs.
- **Cron agent runs** that aren't time-sensitive should go through the Batch API (50%
  off). Do this after the prototype.

## 4. Persona posts

- Add `chat:write.customize` to `internal/slack/oauth.go:20`.
- `Client.WithPersona(username, iconEmoji)` in `internal/slack/client.go`.
- Workspaces must reinstall. On `missing_scope`, retry without the persona.
- Bot posts are already filtered (`internal/slack/handler.go:75`), so there are no
  loops.

## 5. Gateway and router

- In `internal/app.go`, before `Agent.Run` (and in `internal/chat/chat.go` for console
  chat), add one Haiku call forced to use a `route` tool (`prompts/system_router.tmpl`).
  It sees the roster of agents the requester can use and the open agent tasks linked to
  the thread, and returns one of:
  - `answer`: fall through to the existing loop. This costs one extra Haiku call per
    DM; accepted for the prototype.
  - `handoff{agent, tasks[]}`: one task per deliverable, so "two posts" becomes two
    parallel runs.
  - `clarify{question}`
  - `followup{task_id}`: a reply in an agent thread becomes a comment and starts a new
    run.
- A name prefix (`^(\w+)[,:]`) skips the router.
- The router also detects corrections and passes them to section 0's capture.
- MCP harnesses route themselves with `list_agents` + `create_task`.

## 6. Admin surfaces

- Tools on both surfaces, admin-only, shared ToolMetas:
  - `list_agents`, `get_agent` (tools shown as direct or global/inherited)
  - `create_agent`, `update_agent`, `delete_agent`
  - `grant_agent_tool`, `revoke_agent_tool`, `set_global_tool`, `set_agent_roles`
  - `list_agent_runs`, `get_agent_run` (reuse `services.FormatSessionEvents`)
  - Formatting helpers go in `internal/services/agents_format.go`.
- Console: `web/console/src/pages/Agents.tsx`, `AgentDetail.tsx` (inherited tools
  greyed out with a "global" chip) and `AgentRuns.tsx`. Routes use the `AdminJSON`
  pattern (`internal/apps/console/urls.go:57`).

## 7. Audit log

- Nightly `agents.prune` (`RegisterScheduledTask`):
  - Delete agent-run `session_events` and finished `agent_task` jobs older than 7
    days.
  - Keep compact `agent_runs` rows and feedback signals for 90 days (for section 9).
  - Keep runs in `waiting_decision`.
  - Keep session rows: memories and decisions reference them, and `session_events`
    has no cascade.

## 8. Code and a script library

- **Ad-hoc analysis**: Anthropic's `code_execution` tool for agents granted it.
  - Python + pandas, no network, about 1,550 free hours a month.
  - Data goes in from Kit's read tools.
  - Not zero-data-retention: container data is kept up to 30 days, so this needs owner
    sign-off per tenant.
- **Library scripts in Starlark** (`go.starlark.net`, in-process):
  - Sandboxing: `SetMaxExecutionSteps`, ctx cancellation, a memory cap.
  - Modules: `json`, `math` and `time` from starlark-go, plus `csv`, `decimal` and
    `re` written for Kit, and a "writing Kit scripts" built-in skill.
  - Data access: `kit.call(tool, args)` dispatches through `Registry.Execute` with the
    caller's ctx, read-only by default. Writes and gated tools still create cards.
- **Tables**:
  - `scripts`: name, description, language, input/output schema, status
    (draft, approved, retired), scope
  - `script_versions`: source, approver, card
  - `script_runs`
  - Scope works like everything else (agent, role or tenant), default deny. Built-in
    shared scripts are embedded in Go. Not skill files: those have no versions,
    approval or run state.
- **Four tools only** (both surfaces, `services.ScriptService`):
  - `save_script` (creates a draft)
  - `run_script` (approved versions only; args validated against the schema)
  - `list_scripts`
  - `approve_script` (`PolicyGate`; the card shows the diff, the schema and a sample
    run)
- **Scheduled scripts**: a job with `script_id` + args runs in the `function` lane with
  no LLM. Output goes to a card, Slack, a task or a memory. **Alert after N consecutive
  failures.**
- **Later, only if needed**: a Daytona (or gVisor) workspace tier for bash, files and
  pandas. Library scripts are copied in when it starts, the DB stays the source of
  truth, and the same `run_script` works with `language: python`.

## 9. Human-driven improvement reviews (Claude Code on a subscription)

Running expensive models in a loop inside Kit would cost too much. Instead, a human
periodically runs Claude Code (Opus, on their own subscription) against the tenant's
Kit MCP to review how things went and improve them. Kit's job is to be **discoverable**
for that.

- **Feedback signals recorded as they happen:**
  - decisions approved, rejected or edited (keep the reason, and the diff between the
    draft and what was approved)
  - tasks reassigned, reopened, or cancelled with a reason
  - router corrections
  - instruction violations, suppression hits, script failures, cost per run
- **Retention**: transcripts are kept 7 days; summaries and signals 90 days.
- **Versioned config**: charters, tool lists, instructions and scripts keep their
  history, for before/after comparison and rollback.
- **MCP tools** (both surfaces):
  - `get_review_digest(since)`: anomalies, worst agents by rejection rate and cost,
    repeat violations, misroutes
  - `list_agent_runs` filtered by signal
  - `get_agent_run`
  - `get_config_history`
- **The review loop**:
  - a `last_reviewed_at` marker, so each review picks up where the last stopped
  - edits made during a review are tagged with that review session, so their effect
    can be measured next time
- **Skills**:
  - a built-in `kit-review` skill (loadable over MCP): procedure, data model, levers
  - `.claude/skills/kit-review.md` in the repo for fixes that need code changes

## Optional: new mail opens a task for an agent

Email intake already runs as `task.email_intake`
(`internal/apps/task/email_intake.go:79`) and `CreateInput.DedupKey` makes task
creation idempotent. Add a nullable `agent_user_id` to the intake settings. When it is
set, intake creates one deduped task per new email, assigned to that agent, which
triggers it. This is the slot for an inbox-triage agent. Still polled; a push trigger
can come later.

## Tests

- Tenant isolation on every new table.
- `EffectiveTools` merge.
- Non-admins refused; agents can't be given `admin`.
- `OnAssigned`: role check, hop and budget guards, the one-live-run index.
- Lane: per-tenant cap; parallel runs of the same agent (extend `lane_test.go`).
- Runner: finish → comment + reassign; no finish → fallback; gate → `waiting_decision`
  → role-scoped card → resume in the same session.
- Persona payload.
- Router parsing; the name-prefix shortcut.
- Pruner keeps waiting runs.
- Anthropic client 429 retry (`httptest`).
- Key validator (rejects `sk-ant-oat`); ctx key overrides global; `Stamp` isolation and
  cache invalidation.
- Instructions: tag-based inclusion; suppressions applied before the LLM.
- Starlark sandbox limits; `run_script` refuses drafts.

## Docs to update when building

- CLAUDE.md: Architecture (agent lane concurrency, agents app, per-tenant keys) and the
  Data Model.
- `docs/agents.md`: user-facing.
- User guide (`internal/skills/builtins/user-guide/SKILL.md`): Agents, standing
  instructions, your own Anthropic key.
- Landing page: one line.
- `.claude/skills/gated-tools-guide.md`: agent-run gate scope and the persona on
  resolve.

## Open questions (proposed answer in brackets)

1. Every DM costs an extra router call. [Accept for the prototype.]
2. The implicit `member` role widens every agent's scope. [Leave it; document it.]
3. An approved gate runs as the approver; the agent's policy is re-checked. [Accept.]
4. Does the daily budget count all spend or only global-key spend? [All spend.]
5. Should tenants with their own key get a higher concurrency cap? [Later.]
6. A task is closed while its decision is pending. [Cancel the card.]
7. `internal/agent/agent.go` is already over 500 lines. [Split it alongside the
   `TerminalOnly` change.]
8. Suppression and instruction default scope. [Tenant-wide for suppressions; ask for
   instructions.]
9. Anthropic `code_execution` isn't zero-data-retention. [Opt-in per tenant.]
