# Agent swarm — named, single-job agents that hand work off through Kit tasks

Status: **proposed**, 2026-12-18; restructured for building 2026-12-19. Nothing here
is built yet. Code references checked against `main` at `4ddb2f3`. The sandbox, kept
files and scripts are a separate, parallel track: `docs/agent-sandbox.md`.

## Why

One agent doing everything gets worse at all of it (context rot). The pattern that
works is several **named agents with one job each**, passing work through a shared
queue, with a human approving at the edges. In the off-the-shelf versions (Claude Code
on a VPS + tmux + a `handoff.md` file + a chat bot per agent), the operator restarts
sessions by hand, nudges every handoff, and gets no memory and no schedules. Kit
already has the hard parts: an always-on service, a scheduler, tasks, memories,
skills, decision cards that pause and resume, and Slack. What's missing is the agents
themselves and the handoff trigger.

- `handoff.md` → **Kit tasks**: role-owned, with status, comments as the handoff log, and an assignee.
- A chat bot per agent → **one Kit Slack bot**, posting as each agent (persona).
- `CLAUDE.md` per agent → an **agent profile**: name, charter, tools, model, roles.
- "Check your own work" → a **decision card** for the human approval at the end.
- Remote-controlling a long session → a **human-driven Claude Code review** over Kit's MCP (P6).

An agent is mostly **an app's tools plus a role, a charter and a trigger**. Examples
for a small brewery: copywriter, inbox triage, inventory clerk, event manager.

## Decisions

- **Agents are Kit users.** A `users` row with `is_agent`, plus an `agent_profiles`
  row. Role membership (`user_roles`) is the data scope, so role filtering and
  `assignee_user_id` work unchanged. The agent runs **as itself**, limited to its roles
  and its tool list. The same roles say who can assign work to it.
- **One Slack identity, with personas**: the Kit bot plus `chat:write.customize`
  (username + icon). No Slack account per agent.
- **The gateway is Kit.** Kit's own loop hands work to an agent with a `handoff` tool.
  Kit picks the agent; the agent's profile picks the model.
- **Tasks are the only bus.** Agents are woken by task assignment or a comment on their
  task, never by another agent's Slack message.
- **Every run is fresh, no compaction.** A run loads charter + role context + task +
  comment log + memory index, and ends with a summary comment (done / left / who's
  next). The comment log is the memory between runs. A run that needs more stops at
  its turn limit, says so, and a new run continues.
- **Runs go in parallel**, with a per-tenant cap.
- **A run's subject user is optional and explicit.** Most runs (a copywriter) have
  none. Only a trigger about a person sets one (inbox triage: one run per mailbox, its
  owner as subject). The subject decides agent + user memory, which personal
  integrations may be used, and where created tasks land. Asking an agent for
  something does not make you its subject.
- **Approvals only at the end, for actions that leave Kit.** Agents run autonomously
  inside what their roles and tool list allow: reading Kit data, creating tasks,
  commenting, saving memory, drafting a decision card never ask. Only a tool whose
  effect leaves Kit (posting to a channel, sending email, a Square write, a social
  post) files a gate card; approving it runs the call. A tool not in the agent's list
  doesn't exist for it. That's the whole policy.
- **Three limits per agent**: turns per run, runs per task, dollars per day.
- **Models**: `default_model` is a `provider:model` string. Only Anthropic is
  implemented, behind a small `Provider` interface.
- **Per-tenant Anthropic key** for cost tracking and allocation (P4).

## Research conclusions (so they don't get re-litigated)

- **Kit can't run on a Claude subscription.** Anthropic requires API keys for products
  and the Agent SDK and forbids routing Pro/Max credentials on behalf of users.
  Max/Team plans include monthly API credits, claimable for a Console org.
  <https://code.claude.com/docs/en/legal-and-compliance>,
  <https://platform.claude.com/docs/en/about-claude/api-credits-for-subscribers>
- **Allowed:** a human running Claude Code on their own subscription against Kit's
  MCP. That is the basis for P6.
- **Hermes / OpenClaw** don't replace or embed Kit: single-operator tools, and Kit's
  value is role scoping, tenant isolation and its apps. Borrowed: channels bound to
  agents, a per-agent "soul" file (the charter).
- **Cost, structurally**: mechanical triggers in code, not LLM runs; 3–8 tools per
  agent (ceiling ~30); a dollar budget per agent; Batch API for cron runs later.
- **Code execution**: the retired `builder` app (`546c521`, 21k lines, 19 silent
  scheduled failures) taught: few tools, a real language, loud failures. The sandbox
  track follows that.
- **No vendor-managed harness or sandbox**: they tie runs to one model vendor.
- **Sandboxes run on tenant-owned machines**, never on Kit's server; see
  `docs/agent-sandbox.md` for what was ruled out.

## How to build this

Built by an agent (Fable) with subagents. Rules for whoever builds it:

- Follow CLAUDE.md. One commit per phase, or per section within a phase, with
  `make prepush` passing. Don't push; Don pushes.
- **Stop and report** before anything marked "Don's steps", and before changing
  production config.
- Re-check each code reference below before relying on it; line numbers drift.
- **Parallel work**: the sandbox track (`docs/agent-sandbox.md`) runs alongside in its
  own subagent and worktree. Its only seam with these phases is the `Sandbox`
  interface defined in P1. Its R2 waits for P1 to merge. Migration numbers are assigned
  last, before each merge.
- P3 and P4 don't depend on P2 and can run in parallel after P1.

| Phase | Scope | Size | Done when | Don's steps |
|---|---|---|---|---|
| P1 | Agents run tasks: data model, agent service, run path, finish tool, gate cards, admin tools on both surfaces | ~2.5k | A test creates an agent over MCP, assigns it a task, the run comments and completes it; an external tool call files a role-scoped gate card, approval runs it and the run finishes | none |
| P2 | The demo: persona posts, status reactions, `handoff` tool, per-tenant lane cap | ~900 | **Demo**: in Slack, "Copywriter, two Instagram posts for Friday's trivia" → two parallel runs, replies as "Copywriter ✍️", a decision card with each draft | Reinstall the Slack app in each workspace; set lane env vars |
| P3 | Scoped memory as rows; standing instructions | ~500 | Agent + user memory is invisible to other users, agents, and the same agent for another subject; a user can list and edit their own | none |
| P4 | Per-tenant Anthropic key | ~600 | With a key set, every AI call for that tenant uses it; `sk-ant-oat` keys refused | Enter each tenant's key in prod; check logs for the unstamped-call warning |
| P5 | First real agents: cron runs with fan-out per subject, code triggers, the promo copywriter, inbox triage | ~1.2k | Both agents run on schedule in a dev workspace end to end | Turn them on per tenant |
| P6 | Console pages, run history, review digest, config history | ~2k | `get_review_digest` returns rejections and cost per agent; a charter edit shows in history | none |

## 1. Data model (P1; additive migration, next free number)

- `users.is_agent BOOLEAN NOT NULL DEFAULT false`. `users.slack_user_id` is NOT NULL
  (`001_initial_schema.sql:18`), so agents get a synthetic `agent:<uuid>`. Set
  `display_name`/`timezone` at creation so `hydrateUser`
  (`internal/models/user.go:55`) never calls Slack for an agent.
- `agent_profiles`:
  - `tenant_id`, `user_id` (PK, FK users, ON DELETE CASCADE)
  - `description` (the charter), `default_model` (default `anthropic:sonnet`),
    `icon_emoji`, `enabled`
  - limits: `max_turns_per_run` (default 20), `max_runs_per_task` (default 5),
    `daily_budget_usd`
  - `created_by`, timestamps
  - The name is `users.display_name`, unique among the tenant's agents.
- `agent_tools(tenant_id, agent_user_id, tool_name, granted_by, created_at)`. No
  approval column: approval comes from the tool's effect.
- `agent_runs`, the audit index:
  - `tenant_id`, `agent_user_id`, `task_id` (nullable, ON DELETE SET NULL), `job_id`,
    `session_id`
  - `trigger` (task, comment, cron, code), `requested_by`, `on_behalf_of` (nullable
    subject), `model`
  - `status`: queued, running, waiting_decision, completed, stopped_limit, failed,
    skipped_budget, skipped_runs
  - tokens (in, out, cache read, cache write), `cost_usd`, `key_source`, `key_suffix`
  - `summary`, `error`, timestamps
  - Unique partial index: one live run per task.
  - The transcript stays in `session_events`; `sessions.user_id` is the agent user and
    `actor_kind`/`actor_label` exist (`112_session_actor.sql`).
- `app_tasks`: `origin_slack_channel`, `origin_slack_thread_ts` (where the agent
  replies) and `on_behalf_of` (the subject, carried into runs).
- `JobTypeAgentTask` in `internal/models/job.go`, excluded from `ListAllJobs` and
  `ListJobsForContext`.

## 2. Agent service (P1)

- New app `internal/apps/agents/`: `app.go`, `service.go`, `tools.go`, `mcp.go`,
  `run.go`, `finish.go`, `provider.go`, `sandbox.go`, `prune.go`, `prompts/`.
- `AgentService` (writes admin-only): Create, Update, Delete (soft), GrantTool,
  RevokeTool, SetRoles (through `RoleService`; refuses `admin`), `EffectiveTools`
  (grants + `models.InfrastructureTools`).
- **Tool effect**: add `Effect` to `services.ToolMeta` (`internal/services/services.go:84`):
  `read`, `internal` (writes that stay in Kit: tasks, comments, memory, briefings,
  decision cards) or `external` (leaves Kit). Classify the tools agents are likely to
  get first. The tool picker offers only classified tools, so an unclassified tool
  can't be granted by accident.
- **Grants compile to the existing job policy** (`models.Policy`,
  `internal/models/job_policy.go:21`): `AllowedTools` = effective tools, `ForceGate` =
  the granted tools whose effect is `external`. No new enforcement path.
- In agent runs `send_slack_message` is pinned to the origin thread
  (`Policy.PinnedArgs`), so replying where you were asked is `internal`. Posting
  anywhere else needs a granted external tool.
- Every user implicitly has `member` (`internal/models/role.go:248`), so agents see
  member-scoped data. Document it.
- `Provider` (`provider.go`): `ParseModelRef("anthropic:sonnet")`; `haiku`, `sonnet`,
  `opus` map to `anthropic.ModelX()`, literal model IDs pass through, unknown providers
  are refused when the agent is saved.
- `Sandbox` (`sandbox.go`): the seam for the parallel track. Open a session, exec with
  a timeout, read, write, list changed files by hash, close. P1 ships the interface
  and an in-process fake only.
- Keep agents out of human-only flows:
  - `syncTenantProfiles` (`internal/scheduler/scheduler.go:153`): skip agents
  - `registryCreator` (`internal/scheduler/registry.go:195`): never pick an agent
  - the roles matrix: show agents with a badge
  - `find_user`: keep agents, tagged `[agent]`
  - `dm_user` to an agent: an error saying to assign a task instead
  - events staff mapping; card push and briefing-ack counts
  - `CardService.ResolveDecision`: agents can't resolve cards

## 3. Run path (P1)

- **Wake hooks**, installed by the agents app through a `task.OnAgentWork` hook (avoids
  an import cycle):
  - `TaskService.Create` and `Update` when the assignee becomes an agent. The caller
    must be an admin or in one of the agent's roles, and the task's role must be one of
    the agent's roles.
  - `TaskService.AddComment` (`internal/apps/task/service.go`) when someone in the
    task's role comments on an agent's task.
  - Code-created tasks (app syncs, P5) use a `system` caller for the app and pass the
    same role check.
- **Enqueue**, in one transaction: agent enabled → runs on this task below
  `max_runs_per_task` → today's spend (since local midnight) below `daily_budget_usd`
  → insert `agent_runs` → insert a run-once `jobs` row (`job_type='agent_task'`, lane
  `agent`, created by the agent, Config with run id, task id, thread and the compiled
  policy) → `scheduler.Kick()`. A refused run is marked `skipped_*`, the task gets a
  comment and is blocked.
- **Runner**: `scheduler.RegisterJobRunner`, modelled on `executeAgentTask`
  (`internal/scheduler/agent_runner.go:36`).
  - `ResumeSessionID` set → continue that session; otherwise a new session through
    `CreateAgentSession`, thread `agentrun-<id>`.
  - `agent.Run` gets the agent user, the persona Slack client (P2; plain client in P1),
    the origin thread, `SystemSuffix` from `prompts/system_agent_run.tmpl`, the
    compiled policy, `Job` (so gate cards resume this job) and the model. Usage goes to
    `cost_usd` via `anthropic.EstimateCost`.
- **Turn limit**: at `max_turns_per_run` the loop stops with `stopped_limit`, still
  writes the summary comment (done and left), and blocks the task.
- **Finishing**: `finish_task_run{summary, outcome, next_assignee?}` on both surfaces,
  through `AgentService.FinishRun`. Writes the comment, then completes, blocks or
  reassigns the task (reassigning to another agent is the handoff). Without a task
  (cron runs, P5) the summary goes on the `agent_runs` row.
  - Add `RunInput.TerminalOnly` so Slack posts don't end agent runs (today `Terminal`
    does, `internal/tools/registry.go:171,808`). Split `internal/agent/agent.go` (852
    lines) in the same change.
  - A run that ends without the tool: a fallback comment, task blocked.
  - As built (after the first live run): a model usually calls `create_decision` and
    `finish_task_run` in one turn. In a `TerminalOnly` run the loop now holds the terminal
    call back when an earlier call in the same turn returned an error, and answers it with
    "not run: create_decision failed above; fix it, then call finish_task_run in its own
    turn", so a run can't finish with a summary that claims a card it never made. The run
    prompt and the tool's description ask for finish in a turn of its own. Only a call that
    returned an error counts; a tool that reports a problem in an ordinary result does not.
    Cost is priced per request from `internal/anthropic/pricing.go`, which is keyed by
    model id (dated suffix removed) with the family as fallback, because generations of one
    family list at different prices (Haiku 5.5 is $0.10/$0.50 per MTok up to a 100K-token
    prompt, Haiku 4.5 $1/$5). A model of no known family is priced at the dearest rate.
    `get_agent_run` shows cached input tokens beside the cost and leaves thinking
    signatures out of the transcript.
- **Approval at the end** (the existing gate path, unchanged): an external tool call
  files a gate card and halts the run as `waiting_decision`. Approving runs the call as
  the approver, posted under the agent's persona when the origin job is `agent_task`
  (`buildResolveToolExecutor`, `cmd/kit/gated_tools.go:57`), then resumes the run so
  it can finish. A card unanswered for 7 days is cancelled and the task blocked. A task
  closed while its card is pending cancels the card.
  - Gate cards get the task's role as scope: add `ExecContext.GateRoleScopes`; today
    `CreateGateCard` (`internal/apps/cards/service_gate.go:35`) passes none, so the
    card is visible to the whole tenant.
- **The demo's approval is a decision card the agent drafts** (`create_decision`,
  effect `internal`): "here are two posts, approve?". Nothing leaves Kit in the demo.

## 4. Slack (P2)

- Add `chat:write.customize` to `internal/slack/oauth.go:20`;
  `Client.WithPersona(username, iconEmoji)` in `internal/slack/client.go`. On
  `missing_scope`, retry without the persona. Bot posts are already filtered
  (`internal/slack/handler.go:75`), so no loops.
- **Status reactions** on the origin message: 👀 when a run starts, ✅ when it
  finishes, ⚠️ when it's blocked.
- **Where an agent posts**: the task's origin thread; else the first Slack channel
  scoped to the task's role; else nowhere (task comment only).
- **Lane concurrency**: `lanePolicies` (`internal/scheduler/lane.go:46`): agent lane at
  `AGENT_LANE_MAX` (default 6), claimed with a per-tenant cap `AGENT_LANE_PER_TENANT`
  (default 3). Retry 429/529 in `internal/anthropic/client.go`, honouring
  `retry-after`. Change the lane comment and CLAUDE.md's "serialized" wording in the
  same commit.

As built (P2): the persona lives in `internal/slack/persona.go`; a `:shortcode:` icon
becomes `icon_emoji`, any other icon text is appended to the name. Reactions go on the
message that asked (`app_tasks.origin_slack_message_ts`, migration 140) and are judged
across every task that message asked for: 👀 stays until the last run ends, ✅ waits for
all of them. An agent replies with `reply_in_thread` (`send_slack_message` is gone).

**Where an agent posts, as built** (this replaces "the first Slack channel scoped to
the task's role" above): the task's origin thread; else the agent's **home channel**,
an explicit Slack channel ID an admin sets on the agent (`create_agent` /
`update_agent` `home_channel`, `agent_profiles.home_channel`, migration 140); else
nowhere, and the work is on the task only. A role's Slack channels are the ones it may
*search* through Kit, can include #general, and say nothing about who should see an
agent's work, so nothing is inferred from them. The first post in the home channel
starts a thread, recorded on the task at once. A run's session is never keyed to a
Slack thread, and Kit's loop refuses any session that belongs to an `agent_runs` row.

**Lane, as built**: a scheduler refreshes `claimed_at` on each job it is running every
minute. A `running` row whose claim is older than `models.JobStaleAfter` (5 min) was
abandoned by a dead process: it stops counting toward the caps at once and is handed
back by a recovery pass that runs every minute, not only at startup. A recovered
`agent_task` job finds its run still `running` and ends it as interrupted (note on the
task, blocked). The agents app's hourly sweep is the second line, at 15 minutes.

**Claims, as built** (migration 142): every claim mints `jobs.claim_token`. The
heartbeat and every post-run write name it, so a run whose row was recovered and
re-claimed cannot overwrite the new claim's row; its heartbeat touches no row, and
its context is cancelled with `scheduler.ErrClaimLost`. A heartbeat that cannot get
through (each has a 10 s timeout) gives the claim up two beats short of the stale
cutoff, so the job is told to stop before anyone else may take it. A decision card
answered while its job is still `running` no longer flips the row to `active` under
its runner (which let the wider lane run one job twice at once): the resume is
recorded (`requeue_pending`) and the finishing runner's own write requeues the job.
Recovery stamps `recovered_at`; an `agent_task` claim that finds its run `running`
ends it as interrupted only when that is set. For the first 15 minutes after start a
scheduler uses the pre-heartbeat 15-minute cutoff, because the process a deploy
replaces never heartbeats.

## 5. Handoff (P2)

- Kit's existing loop (`internal/app.go`, and `internal/chat/chat.go` for console
  chat) gets a `handoff{agent, tasks[]}` tool. Its description lists the agents the
  requester can use (name + one-line charter). One task per deliverable, so "two
  posts" is two parallel runs. Kit asks its own questions in the thread.
- A name prefix (`^(\w+)[,:]`) skips straight to that agent.
- A reply in an agent's thread becomes a task comment and wakes the agent, in code,
  with no model call.
- MCP harnesses route themselves with `list_agents` + `create_task`.

As built (P2): the name prefix is matched against the names of agents the sender may
use (longest first, then `,` or `:`), not `\w+`, so multi-word names work and an
ordinary sentence with a comma doesn't trigger it. It still makes **one** small-model
call: Kit's loop restricted to `handoff` and `reply_in_thread` and pinned to that
agent, because splitting "two posts" into two tasks needs a model. What it skips is
Kit's tool catalog and the choice of agent. A message reaches Kit by @mention or DM
as before. A thread reply goes to the thread's **blocked** agent tasks (at most 3),
else to the one open agent task if there is exactly one, else it is not taken; its
author must already be a Kit user in the task's role and a full workspace member (no
guests, no Slack Connect externals). A taken reply gets a 📥 reaction and is stored as
the person's exact words, with the Slack source beside it. Interactive model calls
(Slack, console and card chat) retry a 429/529 for at most 10 s in total. `list_agents` is open to everyone: a non-admin sees only the agents they
may hand work to, by name and the first line of the charter. `handoff` is on MCP too.

## 6. Scoped memory (P3)

Claude Code-style memory: named memories, an index in the prompt, the body read on
demand, and scopes that keep each memory where it belongs.

| Scope | Who sees it | Example |
|---|---|---|
| tenant | every run and every person | "We close at 9 on Sundays" |
| role | runs and people in that role | "Marketing never posts prices" |
| agent | that agent, in any run | "Instagram copy stays under 150 words" |
| agent + user | that agent, only in runs whose subject is that user; and that user | inbox triage's ignore rules for Don's mailbox |

- **Rows, not files, for now.** Extend the existing `memories` table: add
  `agent_user_id`, `subject_user_id`, `kind` (fact, feedback, reference), `name`,
  `description`, `expires_at`, `last_read_at`. Tenant and role scope use the existing
  scopes; a row with `agent_user_id` set is visible only to that agent (and, with
  `subject_user_id`, only in that subject's runs, and to that user). Isolation is in
  the query, not the prompt. Memory moves to the sandbox track's file store later, if
  ever.
- **Index in the prompt**: name + description of every memory the run may see, about
  200 lines per scope at most; the agent reads a body with `get_memory`. This replaces
  the 5-newest limit (`internal/services/context.go:56`) for agent runs, and for
  people's chats retrieval moves to relevance.
- **Tools**: extend the existing `save_memory`, `get_memory`, `search_memories`,
  `forget_memory` (both surfaces) with the scope and `kind`. Agents may write agent,
  agent + user (their current subject only) and role scope; tenant memory is written by
  people. A save over the cap fails and tells the agent to merge or prune. The
  description says: store what Kit's data doesn't hold (preferences, corrections),
  never copies of menu, event or task data.
- **Standing instructions are feedback memories.** Kit's loop catches corrective intent
  ("stop", "don't", "always", "next time"), restates the instruction, asks its scope
  and optionally an end date, and saves it. A clash with an existing one asks whether to
  replace it.
- **A user sees and edits their own** agent + user memories ("what do you remember
  about me?").

As built: an agent's run also gets, written out in full above its index, the standing
instructions **people** wrote where it reads: the workspace, its roles, the agent
itself, and the agent about the run's subject (at most 30, each cut at 1000 bytes, the
same bounds as a person's chat). Nothing an agent wrote is among them, its own notes to
itself included; those stay index lines. A loop clamped to tools without `save_memory`
(the name-prefix handoff, scoped chats) is not given the guidance on taking a standing
instruction, since it could not save one. The `handoff` description tells whoever writes
the tasks to copy the person's specifics across, add no requirements they didn't state,
and quote an ambiguous date in their words.

## 7. Per-tenant Anthropic key (P4)

- **Storage**: the integrations framework (tenant scope, encryption, admin-only setup
  page). Register `TypeSpec{Provider:"anthropic", AuthType:"api_key", Scope:
  ScopeTenant}` (`internal/apps/integrations/types.go`). Keep `key_suffix` in the
  non-secret config. No migration.
- **Validation**: a `TypeSpec.Validate` hook in `handleSetupPost`
  (`internal/apps/integrations/web.go`): accept any `sk-ant-` key (real API keys also
  begin `sk-ant-usr`, so `sk-ant-api` is not required), refuse `sk-ant-oat…`
  (subscription OAuth) citing Anthropic's terms, test with `GET /v1/models`. Never log
  the key.
- **Tools** (both surfaces, admin-only): `set_anthropic_key` returns the setup URL (the
  key never passes through chat), `anthropic_key_status` (masked), `clear_anthropic_key`
  (`PolicyGate`).
- **Selection**: `anthropic.WithKey(ctx, …)`; `Client.CreateMessage`
  (`internal/anthropic/keys.go`) prefers the key on the ctx.
  `internal/llmkeys.Stamp(ctx, pool, enc, tenantID)` with a ~60 s cache, invalidated on
  upsert or delete. Stamp in `agent.Run`, `Scheduler.dispatchTask`, the MCP and console
  middleware, `HandleSlackEvent`, and the detached goroutines
  (`task/resolutions.go:182`, `task/categorize.go:90`).
- **Every AI call for a tenant** uses its key once one is set. Tenants without a key
  stay on the global key. An unstamped call uses the global key and logs `slog.Warn`
  (a bug to fix). The model resolver stays on the global key.
- A 429 on a tenant's key cools down only that key, for that model. The global key is
  shared, so it is never parked locally; the client's retry loop handles its 429s.
  The retry loop knows about the cooldown: after a tenant key's 429 it waits until
  the key's rest ends (the `retry-after`, 10 s when there is none, 1 s when it says
  zero or a past date) and then makes a real request, so one 429 followed by a 200 is
  two calls and a success whatever the header. A rest longer than the caller's retry
  budget (10 s for a person waiting) or than one wait may be (60 s) ends the call at
  once with the `CooldownError`, without sleeping; the person is told it is the key's
  rate limit and roughly how long, not to start a new thread. A rejected key (401) and
  a key that may not use the model (403) are never retried. A run that resumes on a
  different key than it started on records `key_source = 'mixed'`. A
  key Anthropic rejects (401 `authentication_error`) mid-run fails the run and notifies
  the admins; never silently falls back. The mark clears on the key's next success.

## 8. First real agents (P5)

- **Code triggers**: app syncs open deduped tasks (`DedupKey`) assigned to an agent.
  `DedupKey` matches across every status, so recurring conditions put a period in the
  key (`keg-low:<beer>:<yyyy-ww>`).
- **Cron runs**: a `jobs` row owned by an agent runs through the agent runner (charter,
  budget, persona, `agent_runs` row, finish tool). A schedule may name a subject set
  (users with email intake on): one run row per subject, so the per-tenant cap applies
  and one user's run can't block the rest. Random delay of a few minutes; no catch-up
  for missed fires.
- **Personal integrations**: a tool using one person's integration (their mailbox)
  works only in runs whose subject is that person. Tasks created in such a run go in
  the subject's role, assigned to them.

As built (P5):

- **Code triggers** are `task.Service().OpenForAgent` (`internal/apps/task/agent_trigger.go`):
  the app passes its name, the agent, the role and a `DedupKey`; the task is created as
  a `system` caller for that app, after the same checks a person's assignment gets (the
  agent exists, is enabled, works in the role). It returns "skipped" with a reason, not
  an error, when the agent can't take it. This is the only place a task's `on_behalf_of`
  is set: `TaskService.Create` drops the field for every other caller, and no tool or
  MCP argument reaches it (`TestSubject_NoToolSurfaceCanSetIt`).
- **Schedules** are `jobs` rows of type `agent_cron` owned by the agent (migration 140
  adds `agent_runs.schedule_job_id`). Tools on both surfaces: `schedule_agent`,
  `update_agent_schedule` (change, pause, resume, delete), `list_agent_schedules`; the
  existing `update_job` also gained `cron_expr`. A fire queues one `agent_runs` row
  and one run-once job per subject (or one with no subject), each starting after a
  random delay under three minutes. A fire is skipped for a subject whose last run from
  that schedule is still live, and a subject set can have one schedule per tenant.
- **`max_runs_per_task` does not apply to scheduled runs**: there is no task. What
  bounds them is one live run per schedule and subject, the turn limit and the daily
  budget. Over budget, a fire records one `skipped_budget` row per day and nothing else.
- **Subject sets** are registered by apps through the leaf package
  `internal/apps/agents/agenthooks` (`SubjectSet{Subjects, Prepare, Finished}`).
  `Prepare` runs in code before any model call and can end the run there ("No new
  mail.") or hand over a brief that is appended to the run's first message; `Finished`
  is told whether the run completed. A run with a subject is `NoExternal`, its cards
  go to the subject alone, and `get_agent_run` shows its transcript only to the
  subject (admins get status, summary and cost).
- **Personal integrations**: `email.MailboxOwner(caller)` is the one place the mailbox
  tools resolve whose mailbox to open. A person gets their own; an agent gets its
  run's subject's, and with no subject the tools are not offered and refuse if called.
  No tool takes a user argument.
- **Built-in agents** are registered the same way (`agenthooks.RegisterBuiltin`) and
  made by the admin tool `add_builtin_agent` (create, roles, grants in one step; undone
  if a step fails). Charters live in each app's `prompts/system_charter_*.tmpl`.
- Scheduled runs use their own prompt templates (`system_agent_cron.tmpl`,
  `user_agent_cron.tmpl`). The sandbox, kept-file and library-script blocks are one
  shared template (`system_agent_workspace.tmpl`) that both system prompts include, and
  `executeCron` opens and closes the run's workspace exactly as a task run does
  (`beginWork`): same lazy sandbox, same sync-back, and for a run about one person only
  that person's `keep/agent/users/<name>/`. A scheduled run has no task, so what
  sync-back refused is appended to the run's summary instead of a task comment (a count
  only when the run is about one person, because an admin can read the summary).

Most scheduled work stays as code: the Square menu check, the Square, shifts, events
and calendar syncs, shift notices, task categorize and resolutions, maintenance.
Mechanical work in code, agents for judgement.

### Events promo copywriter (first)

The events promo list (`internal/apps/events/promo.go`) computes due items that people
do today. Code opens a deduped task per due item (`promo:<event>:<channel>:<step>`)
assigned to the Copywriter. Tools: `get_event`, the poster tools, `create_decision`,
`finish_task_run`. Memory: channel voice (agent), "never post prices" (role). Output:
a draft on a decision card; approving marks the item done.

As built (P5): off by default. `events_promo_copywriter` (admin, both surfaces) names
the agent and the role whose people approve (`app_event_promo_copywriter`, migration
146); `off: true` removes the setting and the promo list behaves as before. A scheduled
task (`events.promo_drafts`, twice an hour, only for tenants with the setting) opens at
most ten tasks a pass through `OpenForAgent`. The dedup key is
`promo:<event>:<channel>:<step>`, and a cadence step adds the time it was last done so
each recurrence gets its own draft. `app_event_promo_drafts` links the task to the promo
item. An agent's card cannot carry a tool on an option and only gate cards resume a run,
so the options on a draft card for a linked task are fixed in code (`Approve and mark
done`, `Decline (leave it due)`, via `agenthooks.OnDraftOptions`; the model's own
options are replaced), and the answer is handled in code by the events app
(`agenthooks.OnDraftAnswered` → `MarkPromo` as the person who approved). No model call
happens on an answer. Default grants: `get_event`, `list_events`, `list_posters`,
`get_poster`, `create_decision`; the poster tools that change a poster are left for an
admin to grant. Model: `anthropic:sonnet`. Un-marking a done cadence item does not
reopen a draft for that recurrence.

### Inbox triage (rewrite of email intake, second)

Email intake (`internal/apps/task/email_intake.go`) is already an agent loop run as the
mailbox owner with all their tools, for up to 25 users in one job. As an agent:

- **Trigger**: cron with fan-out per subject, one batch of new mail per run.
- **Code first**: dedupe by Message-ID across the tenant (as built: alongside
  `email:<user>:<uid>`, which stays the task dedup key); strip hidden text (HTML
  comments, zero-width characters) before the model sees mail; fix the watermark
  (the legacy scan keeps only the newest 40 since its watermark, `email.SearchSince`).
  The intake bug is fixed here, not before.
- **Tools** (Haiku): `search_emails`, `read_email`, `read_attachment`,
  `find_similar_tasks` (replaces the 500-task `list_tasks` dump), `create_task`,
  `create_briefing`, the memory tools, `finish_task_run`. Nothing external, so it never
  asks.
- **Memory**: agent + user for ignore rules and "this bill is on autopay"; agent for
  general heuristics.
- **Teach it**: cancelling a task with a reason (`TaskService.Cancel`) offers "ignore similar
  ones?", saved to the subject's agent + user memory. MCP `create_task` also needs
  `source_email_uid` (a parity gap today).

## 9. Admin, audit and review (P1 tools, P6 the rest)

- **Tools** (P1, both surfaces, admin-only, shared ToolMetas, formatting helpers in
  `internal/services/agents_format.go`): `list_agents`, `get_agent`, `create_agent`,
  `update_agent`, `delete_agent`, `grant_agent_tool`, `revoke_agent_tool`,
  `set_agent_roles`, `list_agent_runs`, `get_agent_run` (reuse
  `services.FormatSessionEvents`).
- **Console** (P6): `web/console/src/pages/Agents.tsx`, `AgentDetail.tsx`,
  `AgentRuns.tsx`, using the `AdminJSON` pattern (`internal/apps/console/urls.go:57`).
- **Prune** (P1): nightly `agents.prune` (`RegisterScheduledTask`) deletes agent-run
  `session_events` and finished `agent_task` jobs after 7 days, keeps `agent_runs` and
  signals 90 days, keeps runs in `waiting_decision` until their card expires, and keeps
  session rows (memories and decisions reference them).
- **Review loop** (P6): a human runs Claude Code on their own subscription against
  Kit's MCP and tunes agents. Kit makes that easy:
  - `agent_signals(tenant_id, agent_user_id, run_id, kind, detail, created_at)`:
    decision approved, rejected or edited (with the diff), task reassigned, reopened or
    cancelled with a reason, run stopped at a limit.
  - `agent_config_versions(tenant_id, agent_user_id, charter, tools, changed_by,
    created_at)`, written on every update, for before/after and rollback.
  - Tools: `get_review_digest(since)` (rejection rate and cost per agent, repeat
    corrections, stale memories) and `get_config_history`.
  - A built-in `kit-review` skill: the procedure and the levers.

As built (P6):

- **Console.** `internal/apps/agents/web.go`, `web_runs.go`, `web_types.go`; pages in
  `web/console/src/pages/Agents.tsx` and `pages/agents/`. Every handler calls the
  `AgentService` method the matching tool calls. All routes are `console.AdminJSON`
  except `GET agent-runs` and `GET agent-runs/{id}`, which are `console.JSON`: the
  service decides what a caller sees, as `list_agent_runs` and `get_agent_run` do. The
  form saves through `SaveConfig` (`config_edit.go`): every part is checked before any
  is written, the parts are applied with the per-part methods the tools use, and the
  whole save is one version.
- **A subject run's summary is withheld too**, not only its transcript
  (`hideFromOthers` in `runs_read.go`): the summary is the model's account of what it
  read. Admins get status, cost, tokens and the error. This differs from P5, where an
  admin saw the summary.
- **Versions.** `agent_config_versions` holds a full JSON snapshot per version
  (`services.AgentConfig`: profile, roles, tools, schedules) rather than charter and
  tools columns, so a diff and a restore need nothing else. A version is written
  after the change, by the service method that made it (`recordVersion`), and only if
  the snapshot differs from the latest one; composite operations run their parts in a
  batch context and write once. Role changes made on the roles page reach it through
  `services.OnAgentRolesChanged`. Existing agents get a version 1 from the migration.
  The version in force for a run is derived by time (`versionInForceSQL`), so the run
  path writes nothing.
- **Restore** (`AgentService.Restore`) is an edit: the same checks, one new version
  with `restored_from`. It does not restore `enabled` or a schedule's paused state,
  and a schedule it re-creates is paused: those two switches start work, and undoing
  a charter should not also start mail triage.
- **Signals** are derived, not written on the run path. `CollectSignals`
  (`signals_collect.go`) fills `agent_signals` from the run row, the transcript (tool
  results that begin `Error: `, by tool name, never their text), the cards the run
  filed (`app_card_decisions.origin_session_id` / `origin_job_id`), and the task's
  event log. It is idempotent (unique on run, kind, source) and runs hourly, before
  the prune (which deletes the transcripts and jobs it reads) and before any read.
  "Draft edited" is `app_card_decisions.revised_at`, stamped by
  `revise_decision_option`: the only edit Kit can know about. A draft's outcome is
  read from the chosen option's id or label (approve/decline words), since a draft's
  options are free text; anything else is "answered". A subject run's signals carry
  no detail text. The doc's "edited (with the diff)" and "stale memories" are not
  built. Kept-file reads are not an input (the sandbox branch is not merged).
- **Review digest.** `agents.review_digest` (`digest.go`), a scheduled task,
  `LLMBound`, Mondays. One Sonnet call per enabled agent with at least 3 finished
  runs since its last digest; the answer is a `propose_changes` tool call, checked in
  code: at most 3 proposals, and `field`/`value` are kept only for six fields a review
  may touch (`charter_append`, the three limits, `model`, `revoke_tool`) with a value
  that field can take. One briefing card for the admin role, with console links that
  open the form prefilled (`?review=&proposal=`). It writes `agent_review_digests`
  and nothing else. The prompt carries setup, counts and quoted notes inside a
  per-call random fence; subject runs contribute counts only.
- **Tools** (both surfaces, admin): `get_agent_signals` (the doc's
  `get_review_digest`), `get_config_history`, `restore_agent_config`,
  `get_agent_review`; `note` on the editing tools; `task_id` on `list_agent_runs`.
- **Built-in switches.** `agenthooks.Builtin` gained `Status`, `Switch` and
  `Schedule`; `agent_profiles.builtin_kind` records which built-in an agent is. The
  Copywriter's switch is the events tool's own code; Inbox Triage's is its schedule.
- **`kit-review`** is an admin-only built-in skill.

## Later (cut from the first build)

- Sandbox, kept files and scripts: their own track, `docs/agent-sandbox.md`.
- A cheap model checking output against feedback memories before it's posted.
- Compiling mechanical instructions into code (skip a sender before the LLM).
- `preview_agent_change`: dry-run a charter edit against recent tasks.
- Agent templates; tools granted to every agent; per-run dollar cap; tasks-per-day cap.
- Batch API for cron runs; card reminders before expiry.
- Merging people's memories and rules into the agent memory model.
- Market comparison and borrowable ideas: `docs/agent-market-notes.md`.
- Next design (tasks as the only trigger, subagents): `docs/agent-tasks-and-subagents.md`.

As built (P5), and where it differs from the list above:

- **The legacy intake is not replaced.** It runs exactly as before for every tenant
  without an active triage schedule. Triage is on for a tenant when an `agent_cron` job
  with `subjects = email_intake` is active and its agent is enabled and not deleted
  (`task.TriageOn`); the legacy sweep and its "run now" button check that first and do
  nothing while it holds (an error reading it counts as on). Pausing or deleting the
  schedule, or disabling the agent, hands the mailboxes back. The watermark fix and
  Message-ID dedupe are in the new path only.
- **Turning on**: `add_builtin_agent kind=inbox_triage`, then `schedule_agent
  agent="Inbox Triage" subjects="email_intake"`. The subject set is the people with
  intake enabled whose own intake schedule is due, 25 a fire.
- **Position** is by UID, per mailbox (`app_task_triage_mailboxes`, migration 144). On
  first enable, and whenever the legacy watermark has moved since triage last set it
  (legacy ran while triage was off), the position is placed just before the first
  message newer than the legacy watermark; a mailbox legacy never scanned starts at its
  end. So neither direction replays. Each completed run advances the legacy
  `last_scanned_at` too. A changed UIDVALIDITY re-places at the end of the mailbox.
  A legacy scan still holding its claim when triage is switched on is waited out.
- **A run** takes up to 40 messages after the position, oldest first, and says so when
  more are waiting. The position moves only when the run completes; a batch whose run
  fails three times is passed over and logged, so one bad batch cannot stall a mailbox.
- **Dedupe**: `app_task_triage_mail` has one row per message read, unique on
  `(tenant_id, message_id)`; a message another mailbox (or an earlier UID) already
  claimed is left out of the batch, and the brief says how many were. The task dedup
  key stays `email:<user>:<uid>`, shared with the legacy path, so the two never make
  two tasks for one message across a switch.
- **Untrusted mail**: for an agent, mail is reduced to what a reader would see
  (`internal/apps/email/visible.go`: comments, non-displayed elements, zero-size,
  transparent, same-colour and off-screen text, simple `<style>` rules, format and
  control characters), headers are cut to one line, the body is capped at 12,000
  characters and each tool result is marked as data. The batch is fenced in the run's
  first message with a marker that is random per run. The standing-instruction
  guidance is only ever rendered for a person's own chat, never in an agent run. The
  model cannot choose a role, assignee, subject or recipient: `create_task` in a
  subject run ignores `role_scope` and `assignee`, and briefings go to the subject.
  People reading their own mail see it unchanged.
- **Which role**: the subject's primary role; with none set, their only role; someone
  in several with no primary gets no task and the run is told why. This is what the
  legacy intake does.
- **Tools**: `find_similar_tasks` (full-text over open and closed tasks the caller may
  see; in a subject run, the subject's roles) and `cancel_task` (`reason`,
  `ignore_similar`) on both surfaces; `TaskService.Cancel` takes a reason and records
  it; MCP `create_task` takes `source_email_uid`. `read_attachment` reads Kit
  attachments, not attachments inside a message.
- **Teaching**: `cancel_task` with a reason, by the mailbox's owner, on a task a triage
  run made, offers to ignore similar mail; a second call with `ignore_similar: true`
  saves a `feedback` memory in the `agent_user` scope for that agent, written as the
  person. It then shows in full under Standing Instructions in that agent's runs about
  that person only. Whether the next similar message is skipped is the model following
  that instruction; code does not filter mail by rule. Cancelling through `update_task`
  or the swipe card does not offer it.

Changed after the P5 review (these replace what the list above says):

- **Triage is on** while the schedule row is `active` or `running` (it is `running`
  for the moment it fires). The suggested cron is `1,16,31,46`, clear of the legacy
  intake's own minutes.
- **Batches** (`triage_batch.go`, migration 144): 10 messages a run, 40 turns for the
  built-in. How a run ended reaches the subject set as an `agenthooks.Outcome`. An
  infrastructure failure (API or key error, budget, cancelled, interrupted) counts for
  nothing. `stopped_limit`, or a second genuine failure, halves the batch (down to
  one); a finished batch doubles it back up to 10. Only one message failing three
  times alone is passed over: its owner gets a briefing with the sender and subject,
  admins one with a count.
- **Dedupe is per mailbox**: unique on `(tenant_id, user_id, message_id)`. Migration
  147 was edited for this (the tenant-wide index is gone from it); a database that ran
  the earlier 147 keeps the old index until it is dropped by hand
  (`DROP INDEX app_task_triage_mail_message`), and until then a message sent to two
  people is still triaged once.
- **Watermark**: triage moves the legacy `last_scanned_at` to `min(newest date, now)`
  and never backwards.
- **UIDVALIDITY change**: re-placed from `last_scanned_at`, not the end of the folder.
  Tasks made after a renumbering are keyed `email:<user>:<uidvalidity>:<uid>`; before
  one the shared `email:<user>:<uid>` key stays.
- **`source_email_uid`** must be a UID recorded for this run's batch; a run makes at
  most batch size + 3 tasks and as many briefings (`takeRunQuota`, counted on the
  mailbox row; briefings through `SubjectSet.BeforeBriefing`).
- **Memory in any subject run** (`services/memory_scope.go`, `models/memory_access.go`):
  saves go to `agent_user` for that subject only; rows a person wrote cannot be
  overwritten or forgotten by the agent; the agent's own `agent`-scope rows that it
  wrote itself are not readable there (rows a person wrote in that scope are). The 200
  cap counts agent-written and person-written rows apart.
- **Hidden text**: `visible_css.go`, `visible_html.go`, `visible_colour.go` cover
  spaced `! important`, CSS comments and escapes, near-white ink on a light background
  (own, `<font color>`, nearest painted ancestor), font-size up to 2px, opacity under
  0.1, clip and clip-path, scale near zero, boxes up to 1px, offsets past -100px or
  1000px, element, attribute and descendant selectors (matched on the last compound,
  so wider than a browser), `<noframes>`, `<iframe>`, closed `<dialog>`, U+034F and
  variation selectors. Not covered: colours set by a stylesheet class, media queries,
  anything needing layout.
- **Ignore rules** keep the sender's address (parsed as an address) and the person's
  reason, and are named per cancelled task so a second does not replace the first. A
  sender line that is not an address gets no rule.
- **Health** (`agents/cron_health.go`): a briefing to admins on the first
  `skipped_budget` of a day and when the last three runs of a schedule for one subject
  failed (once per streak). A mailbox whose last three runs could not open it is
  retried hourly and sorted after healthy ones before the cap of 25. A `queued` cron
  run whose job is gone is failed at the next fire rather than blocking its subject.
- `read_attachment` is no longer granted to the built-in.

Scheduler, jobs and the rest, from the same review:

- **A job cut short** (its context cancelled under it: the claim looked lost, or Kit
  is stopping) is left `running` for the recovery sweep. Only a run that returned
  without that records its outcome on the detached context (`scheduler.cutShort`).
- **Resume marker**: the claiming UPDATE takes `resume_session_id` off the row and
  returns the value it took, so a second answer in the same session after the claim
  is kept. `ClearTaskResumeSession` is gone.
- **Slack**: an `app_mention` with a `bot_id` and no app id is dropped
  (`OuterEvent.MentionDropReason`); another app's post is answered only when it says
  which app it is.
- **`update_job`** refuses `agent_task` and `agent_cron` rows on both surfaces, for
  edits and deletes. A scheduled run's external tools are removed again when it
  starts, from the run itself, whatever the policy stored on its job row says.
- **Schedules**: a unique index (migration 143) allows one `agent_cron` row per
  subject set per tenant; `UpdateSchedule` applies its change and a pause in one
  transaction.
- **Budget** is checked again when a queued run starts; one that would start over
  budget ends `skipped_budget` without a model call.
- **`agenthooks.DraftOptions`** returns an error when the run's task cannot be looked
  up, and the card is then not created.
- **Copywriter**: the approving role is stored by id (migration 143).

## Tests

- Tenant isolation on every new table and column.
- `EffectiveTools`; grants compile to `AllowedTools` + `ForceGate`; unclassified tools
  can't be granted.
- Non-admins refused; agents can't get `admin`.
- Wake hooks: role checks on assign and comment; runs-per-task and budget guards; the
  one-live-run index.
- Lane: per-tenant cap; parallel runs of one agent (extend `lane_test.go`).
- Runner: finish → comment + reassign; no finish → fallback; turn limit →
  `stopped_limit` with a summary; external call → `waiting_decision` → role-scoped
  card → approval runs it under the persona → resume in the same session; 7-day expiry.
- Read and internal tools never file a card.
- Persona payload; `handoff` one task per deliverable; name prefix; thread reply →
  comment → run with no model call.
- Memory: index and reads only from the run's scopes; agent + user memory invisible to
  others; a user lists and edits their own; agents can't write tenant scope.
- Subject: personal integrations only in that subject's runs; cron fan-out gives one
  run per subject.
  (`internal/apps/agents/cron_test.go`, `trigger_test.go`, `triage_test.go`,
  `triage_switch_test.go`, `copywriter_test.go`, with the fake IMAP host in
  `internal/apps/email/emailtest`.)
- Anthropic 429 retry (`httptest`); key validator; ctx key overrides global; `Stamp`
  cache invalidation.
- Pruner keeps waiting runs.
- P6 (`internal/apps/agents/`): `console_test.go` (admin end to end, non-admins,
  another tenant's ids, a subject run's transcript, built-in switches),
  `versions_test.go` (one version per edit path, restore), `signals_test.go` (a
  scripted scenario), `digest_test.go` (card, proposals, no change, no subject data,
  tenant key), `review_skill_test.go`.

## Docs to update when building

- CLAUDE.md: Architecture (agents app, agent lane concurrency, per-tenant keys) and
  Data Model.
- `docs/agents.md`: user-facing.
- User guide (`internal/skills/builtins/user-guide/SKILL.md`): agents, standing
  instructions, your own Anthropic key. Landing page: one line.
- `.claude/skills/gated-tools-guide.md`: gate scope and persona on resolve.

## Answered questions (2026-12-19)

1. Every DM costs an extra router call. **Moot**: the router is a `handoff` tool in
   Kit's own loop.
2. The implicit `member` role widens every agent's scope. **Leave it; document it.**
3. An approved gate runs as the approver. **Accepted**, posted under the persona.
4. Budget: all spend or only global-key spend? **Moot**: with its own key, all a
   tenant's AI is on that key.
5. Higher concurrency for tenants with their own key? **Not yet.**
6. A task closed while its decision is pending. **Cancel the card.**
7. `internal/agent/agent.go` is 852 lines. **Split it** with the `TerminalOnly` change.
8. Ignore rules and instructions: **scoped memory** (section 6); ignore rules live in
   inbox triage's agent + user scope.
9. Tenant files on the tenant's own runner machines. **Fine**; wiped per session.
10. Role-scope kept files save immediately, with version history. **Yes.**
11. Users can see and edit what an agent remembers about them. **Yes.**
12. Not every run has a user. **The subject is optional and explicit.**
13. Which actions need approval? **Only ones that leave Kit, at the end.** Agents
    don't ask to read or write inside Kit within their roles.
