# Agents v2: triggers create tasks, tasks wake agents, plus subagents

Status: agreed design, being built (2026-12-20). It reworks parts of what is
already on the `agent-sandbox` branch (swarm P1–P6, sandbox R1–R4). Nothing on
the branch is released, so it changes freely, migrations included (edit them in
place). Read `docs/agent-swarm.md` and `docs/agent-sandbox.md` first; this doc
says only what changes.

## Why

Built-in agents, app-specific trigger tools and agent cron schedules made agents
something code defines. They should be things a person defines in the console
or over MCP: a charter, a model, roles, tools and skills. Kit ships with no
agents. The guarantees that code gives today stay as code, but they move into
**trigger kinds and tools**, not into special agent kinds.

## Principles (checked against Aug–Dec 2026 sources)

1. One agent per domain, broadened with skills. Group tools by intent and keep
   each agent under about 30 tool definitions.
2. Split into a separate named agent only for: different permissions or trust
   (sends externally, reads raw untrusted input), a different model or cost, a
   reviewer whose independence matters, real parallelism or context overflow,
   tool-selection failures or conflicting instructions, or a separate budget and
   off switch.
3. A handoff between agents is lossy and costs a run. Gather, draft and polish
   in one run. Context isolation inside a run is a **subagent**, not another agent.
4. No manager or orchestrator agents for decisions a request, a task or a
   trigger already made. People decide through cards.
5. Predictable work is code (a trigger or a script). An agent does only the
   judgment step.
6. Skills hold procedure and knowledge. Agents hold identity, permissions,
   budget and accountability.
7. Prove a split with evals before keeping it (10+ golden cases, each run more
   than once).

Main source: Anthropic, "When to fold subagents into your main agent loop",
2026-10-22,
https://claude.com/resources/articles/building-agents-when-to-fold-subagents-into-your-main-agent-loop.
Also AWS Builder Center, "Before you build a multi-agent system, try skills",
2026-10-20. Market comparison: `docs/agent-market-notes.md`.

## 1. The model

**Tasks wake agents.** A run starts only from a task: the task is assigned to
the agent, someone comments on it, or its wake date arrives. This is the
existing `OnAgentWork` path; it queues the run, so budgets, turn limits and the
agent lane apply. Every run has a task: one audit trail, one visibility rule
(the task's role), one place for cards and comments. Assignment and comments
are not triggers; they are how an agent is woken.

**Triggers create tasks.** A trigger is something outside the tasks themselves
that decides there is work. Apps and integrations register **trigger kinds** in
code. A person connects a kind to an agent with a **binding**, in data.

- A trigger kind declares:
  - a name, a description and a settings schema;
  - how it fires: a poll function (poll kinds) or a `jobs` row (the schedule kind);
  - an optional payload loader, run at the start of a run;
  - an optional `Settled(binding, task, outcome)` hook, run at the end of every run
    on its tasks;
  - traits: `untrusted_input`, `sets_subject`, `personal` (needs each person's
    opt-in).
- A binding (`trigger_bindings`, with `tenant_id`) holds: the kind, the agent,
  the role that owns its tasks, settings, enabled, created_by. A kind can have
  many bindings; each keeps its own state (cursor, pending batch).
- Poll kinds run as one `scheduler.RegisterScheduledTask` per kind, in the
  function lane, with no model call. Each tick loops over the kind's enabled
  bindings. No enabled bindings means no work.
- A firing opens zero or more tasks through `task.OpenForAgent` (a dedup key is
  required). How many is the kind's choice: email batches per person, promos go
  one per item.
- Only admins or members of the binding's role can create or edit a binding.
- Polling only for now. Push (webhooks) can be a later kind of trigger.

**Payload.** The task holds only ids. The run builds the payload (the mail
batch) at its start into the session, as `cron_run.go` prepares the triage
brief today, and skips that on resume. Untrusted payload goes in the first user
message, never the system prompt. The system prompt is charter, roles, skills
and the memory index.

**Closing.** The agent closes its task with its finish tool and a summary
comment. A run that dies (turn limit, crash, budget) leaves the task open with
the failure shown. Its trigger's `Settled` hook still runs with the outcome.

## 2. Guards that stay in code

- **Subject.** Only a kind with `sets_subject` can put a subject on a task, and
  only through `OpenForAgent` from Go. No tool or MCP call carries one.
- **Personal triggers.** A `personal` kind fires for a person only if they have
  opted in to that binding (`trigger_optins`, person × binding, with
  `tenant_id`, off by default). People opt in on their settings page (a list of
  the bindings that may read their data, one switch each) or in chat, with tool
  parity on MCP. No admin gate: the person's opt-in is the safeguard.
- **Subject privacy.** A personal trigger's own task is a **personal task**:
  scoped to the subject (a user scope), so it is read by that person, its
  assignee agent and admins, and by nobody else, role members included. Only
  Go can make one (`OpenForAgent` with `Personal`); no tool input can. The
  agent need not hold a role to take it: the person's opt-in replaces the role
  check. Tasks the agent then creates for the person (`CreateForSubject`) stay
  in the person's role, as today. Runs on a personal task stay hidden from
  admins, as now (`console_subject_test.go`). In a subject run the finish summary must not
  carry mail content.
- **Untrusted input.** A kind with `untrusted_input` refuses to bind to an agent
  that holds any external-effect tool. The check runs at bind time, whenever the
  agent's tools are edited, and at run start.
- **Refused bindings cost nothing.** Before fetching anything, the poll runs
  `checkCodeTrigger` (agent exists, enabled, in the role). A refused binding
  fetches nothing, keeps its cursor, and shows why in the console.
- **Run quotas.** The caps on tasks and briefings per triage run move into
  `CreateForSubject`, counted on the pending batch row.
- **Budgets.** `checkLimits` in `Enqueue` already applies to every wake.

## 3. Trigger kinds

**`email.new_mail`** (email app; `untrusted_input`, `sets_subject`, `personal`).
Every 15 minutes, for each binding and each opted-in person:
- It owns everything the triage code guarantees today: the cursor, Message-ID
  dedupe, batch size and halving, skipping a poison message after three failures
  alone (with a briefing), hidden-text stripping (`internal/apps/email/visible.go`)
  and quoting.
- The triage tables (`app_task_triage_mailboxes`, `app_task_triage_mail`) gain
  `binding_id` in their keys and the Message-ID unique index, so two bindings on
  one mailbox don't see each other's mail as duplicates. Claims key on a batch
  id the poll mints and encodes in the task's dedup key (`mail:<batch>`): the
  task does not exist yet at claim time, and a task can have several runs. A
  deleted binding's rows are dropped (`Deleted` hook).
- While a binding+person has a pending batch, the poll does not open another
  task. If its run died, the poll wakes the same task again (`WakeIfDead`). If
  the binding was repointed, the old agent's task is cancelled and the batch is
  dropped, uncounted. A person who opts out has their waiting batch cleared at
  the next poll.
- The payload loader builds the batch into the run's first message at run start
  (never on resume) and rechecks opt-in. If the person opted out, the run skips
  and `Settled` clears the pending batch without moving the cursor. A later run
  on the same task (a comment, a reassign) gets no payload and is not cancelled.
- `Settled` moves the cursor, halves batches and skips poison mail, as the
  schedule's finish hook did. An infrastructure outcome keeps the batch in
  flight and is never a strike; a run that fails before the model was called
  counts as infrastructure too.
- **The legacy intake is gone.** The sweep, its schedule and the per-person
  switching are removed; `email_intake` is no longer a subject set. The old
  `app_task_email_intake` table stays in place, unused: migrations are additive
  and nothing drops it. The one thing read from it is the watermark
  (`last_scanned_at`), once: when a person is first placed by any binding of
  this kind, the cursor starts where the old intake stopped; with no old row,
  or when another binding already placed them, it starts at the end of the
  mailbox. Nothing is replayed and nothing after that point is skipped. The same first placement copies the old row's
  `extra_instructions`, if any, into a standing instruction for the binding's
  agent about that person (once; never duplicated). The
  Tasks-settings page is now the person's opt-in list for these bindings
  (`set_trigger_optin` is the same switch). The Inbox Triage built-in remains
  as a ready-made agent (charter and tools) to bind.

**`events.promo_due`** (events app). A poll kind (twice an hour). It opens one
task per promo item that comes due, for the binding's agent in its role, with
the dedup key `promo:<event>:<channel>:<step>` (a cadence step adds the time it
was last done, as before; the binding namespace is added by the trigger code).
At most ten per poll. Drafting is unchanged: same task text, same card, and
approving it marks the item done in code. It replaces the `events_promo_copywriter`
tool, the `events.promo_drafts` scheduled task and the setting that chose the
agent: the binding decides now. A workspace has one binding of this kind (the
kind's `SingleBinding` trait), so promos are never drafted twice.

**`schedule`** (`agents/schedkind`, wired by the agents app). Not polled: each
binding is a `jobs` row of job type `trigger_schedule` (function lane, no model
call), made, rescheduled and paused or deleted in the same transaction as the
binding (`TriggerKind.Saved` / `Removed`). Settings: `cron` (the workspace's
timezone, as other jobs), `title` and `description` with `{year}`, `{month}`,
`{month_name}`, `{quarter}` and `{date}` (the title must hold one, unknown ones
are refused), `priority`, and `due_days`: days after the period's scheduled
instant, not after the task opens, so a task made up after downtime can already
be overdue. Each firing calls `OpenForAgent` through the same Open as a poll, so
the refusal check, the role and the binding tag apply. The dedup key is
`schedule:` plus the filled-in title, so a re-fire never makes a duplicate and a
different period never collides; editing a title mid-period opens a second task
for that period. The period comes from the scheduled instant, not from when the
job ran: after downtime the runner makes up each missed instant in order (the
latest 62 if more were missed), in the workspace's timezone as it is when it
fires. A firing that fails or is refused (agent off, not in the role) does not
give up its instant: the job keeps it as `resume_at` in its config and tries
again from it (5 minutes after a failure, an hour after a refusal, the reason in
`last_error`), so the task is made once the cause is fixed and names the right
period. A resumed or edited binding starts from its next fire; fires missed while
it was switched off are not made up. Deleting an agent deletes its bindings. It
does not wait for the last period's task to close.
The LLM `create_job` jobs stay as they are.

## 4. Routing to another agent

Today every task Triage creates lands in the subject's own role.
- **When to route** is a standing instruction scoped to *the agent and the
  person* ("Downtown Dialog requests go to Marketing"). Only people write those,
  in chat or the console (the scoped memory write path already guards this).
- **Where routing may go** is a per-person **handoff list**: the agents that
  person's mail may be routed to. The person sets it on their settings page or
  over MCP, because it is their mail being exposed to another role. They can add
  only an agent they could assign a task to themselves.
- **The `route_task` tool enforces it** (both surfaces; refused outside a
  subject run). Inputs are a target agent, a short stable `key`, and extracted
  fields only: what is asked (500 chars), a deadline, who asked (200), a title
  (120). There is no free-form body: code builds the description from the
  fields. Code requires the target to be on the **subject's** list and still
  assignable by them (the assign check, run as the subject, per role), and puts
  the task in the target's first role (by name) that the subject also holds; if
  there is none, it refuses. The task is assigned to the target, has **no
  subject** (so the receiving agent never gets the person's memory or mail), and
  carries the dedup key `route:<subject>:<target>:<key>`.
- **Duplicates.** If a task with that key is open, the routing code adds a
  comment with the new fields instead of making another (the triage agent
  cannot see the other role's tasks); if it is closed, the call is refused. The
  reply is only "created" or "commented" plus the title the caller passed, never
  the other role's task content. A creation counts against the batch's task
  quota like `CreateForSubject`; a comment does not.
- **Delegation changes two things.** If the target holds `mail.read` from the
  subject (see docs/agents.md, "Delegations"), the routed task carries the
  subject: `routeTask` copies it from the routing run's own caller, never from
  an argument, and still puts the task in the target's role. Its runs are
  subject runs (transcript and summary to that person only) and the agent may
  read their mailbox; if it also holds `mail.send`, its `send_email` calls are
  gated and the cards go to the person alone. Without the delegation nothing
  changes. An optional `source_uid` names a message in the triage batch: code
  looks it up and stores its Message-ID, From and Subject on the task, so a
  `send_email` in a run on it threads under that message and its card reads
  "Reply to <sender>, re: <subject>" (both quoted: they are the sender's words).
- **Mail-built tasks** carry `from_mail` (and the person's id). A run on one may hold external tools, which are always gated (the stored policy is re-hardened each stretch), and every gate card opens with a banner naming whose mail it came from.
- **The list** is `app_task_handoff_targets` (tenant, person, agent). Tools
  `list_handoff_targets`, `add_handoff_target`, `remove_handoff_target` on both
  surfaces and a section on the Email intake settings page. Only the person
  edits their own list; agents are refused all three. Entries that stop being
  assignable (agent off, person left the role) stay listed, marked unusable, and
  are refused at route time.
- **Standing rules** need no new storage: a scoped memory (`agent_user`, kind
  feedback) written by the person. The run shows it under Standing Instructions
  (agent-authored memory never is), and the model cannot overwrite or forget it.

## 5. Subagents

A subagent is a short-lived, fresh-context loop **inside one run**. It is not a
named agent: it has no identity, no tasks and no budget of its own. Nothing
crosses between agents, so tasks stay the only bus.

The tool is `run_subagent(instructions, input, tools, model, max_turns)`, or
`run_subagent(preset, input)`. It returns the subagent's final text. It exists
only inside an agent run (like the workspace tools), so it is not on MCP.

- **Tools are a subset of the parent's grants,** passed explicitly: read tools,
  the sandbox tools (`bash`, `read_file`, `write_file`, `edit_file`, `glob`, in
  `internal/apps/agents/workspace_tools.go`), `run_script`, `load_skill` and
  `load_skill_file`.
- **Never allowed**, even if the parent holds them: anything that changes Kit
  state or leaves Kit: cards, creating, updating, commenting on, completing or
  routing tasks (`route_task`, `finish_task_run` included), memory writes,
  briefings, every external-effect or gated tool, and `run_subagent` itself.
  This is an allowlist decided in code (`subagent_policy.go`): a tool qualifies
  only if it is classified read (`EffectRead`) or is one of the sandbox tools,
  `run_script`, `load_skill`, `load_skill_file`. An unclassified tool is refused.
  A refused call returns an error listing what the parent may pass.
- **Model:** the same price as the parent's or cheaper, compared by list price
  (`anthropic.RelativePrice`), default the parent's. The subagent does not see
  the parent's charter: its system prompt is `prompts/system_subagent.tmpl` plus
  the instructions, and the input is its first user message.
- **Shared workspace:** the subagent works in the parent's sandbox; what it writes there is the parent's, and kept files sync back as usual. Its Slack client, thread, gate banner and subject are the parent's, and a panic in one of its tools becomes an error result. The parent
  waits while it runs, so writes can't collide. Parallel subagents (later) each
  get their own subdirectory.
- **One level deep:** a subagent can't call `run_subagent`.
- **Turn cap and spend:** default 10 turns per call, at most 30 (more is
  refused, not clamped). Each subagent model call is charged into the parent
  stretch's usage tally, so it lands on the run's cost and counts toward the
  agent's daily budget. Kit has no separate per-run dollar cap, so the daily
  budget is the one checked: before a call and before every subagent turn,
  recorded spend plus the stretch's unrecorded spend must be under it, or the
  subagent stops and the parent is refused further `run_subagent` calls.
- **Subject rules carry over:** the subagent sees only the input it is handed,
  and in a subject run its reads are limited exactly as the parent's are.
- **Transcript:** recorded under the parent run, as `subagent` session events in
  the parent's session (phases start, turn, tool_results, end, tagged with a
  per-call id; the start event keeps the preset name, lengths and a 500-character preview of the instructions and input, not the full prompt). Replay of the parent's conversation ignores them. Visibility is
  the parent's: `GetRun` shows them only to a subject run's subject.
- **Resume:** an unfinished subagent call reruns from scratch when its parent
  resumes. That is safe because it has no effects outside the workspace.
  `run_subagent` counts as a sandbox tool for resume; the resumed parent is told
  the call was not carried on and calls it again (a new call id).

**Skills drive it.** A skill's text can say "do X in a subagent". A skill can
also declare a **preset** in its metadata, with fixed instructions, tools and
model, so the agent doesn't improvise them. Skills store only name,
description and body (SKILL.md frontmatter is split into columns on save), so a
preset lives in a skill file named `presets.json`: an object of preset name to
`{instructions, tools, model, max_turns}`; empty `instructions` means the skill's
own body. The call is `run_subagent(preset: {skill, name}, input)`, and the
preset's values go through the same checks as a free call. Reviews are just a preset: the
ai-slop-detector skill becomes the rubric for a fresh-context check that sees
only the draft. There is no `review_with_skill` tool.

**Read tools save to a file.** Square and Drive read tools take an optional
`save_to: "raw/square-2027-01.json"`. With it, the result goes straight into
the workspace and the tool returns only a short summary (size, row count,
columns). Raw data then never passes through a model, which fixes the
QuickBooks P&L overflow. It is refused outside sandbox runs, and on MCP (the
argument is in the shared schema; the MCP handler answers with a clear
error). Paths are workspace-relative scratch paths: not under `keep/` (copy
there with bash), and a result over the 25 MB one-file cap is refused, not
cut. Built so far: the shared helper `tools.SaveResult` and
`square_list_shifts`, `square_sales_report` and `drive_download`.
QuickBooks waits on the credentials question (section 9).

## 6. Agents for Gravity / Third Space (from `../automation`)

Created by hand in the console; Kit ships none.

| Agent | Charter | Why it's separate |
|---|---|---|
| **Marketing** (rename of Copywriter) | Everything the public reads, in the house voice. Later also ads and Meta posts | Public voice, its own off switch. Split paid ad spend out only if it needs its own budget |
| **Inbox Triage** | Turn each person's mail into tasks | Reads raw untrusted input, so it holds no external tools |
| **Finance Analyst** (new) | Build the month's numbers, tie them out to the cent, put them in front of a person. Never file, pay or post | Money data needs tight roles, its own budget and its own off switch |

Rename Copywriter everywhere: the agent, its charter, docs and tests. Promo
drafting becomes one of Marketing's skills.

## 7. Use cases

**Downtown Dialog.** The `email.new_mail` binding on Don's mailbox opens a
triage task with Don as the subject. Triage applies Don's standing rule and
handoff list and creates "Downtown Dialog: January, due the 27th" for Marketing
(extracted fields, no subject), or comments on the open one. Marketing loads its
skill, pulls events with a cheap subagent, drafts, renders the graphic with a
script, runs the review preset and files a card. Don approves; he sends the
reply, or a gated send-email tool does if one exists.

**Colorado sales tax.** A `schedule` binding creates "Colorado sales tax:
{month}" in the finance role for the Finance Analyst on the 2nd, due the 20th.
Square and the distribution workbook are pulled with `save_to`, then the four
`sales-tax/` stages run as library scripts. A script's "needs an answer" stop
(exit 3) becomes a question on a card. `config.json` is a kept file. The card
holds `return.md` with the tie-out; Don keys it into SUTS and pays.

**Month-end sales report and burn rate.** The same shape as sales tax.

**Commission, brew plan, wholesale refresh.** Scheduled scripts with no model
call. They open a task only on failure or stale data.

**Event promos.** `events.promo_due` opens the task; Marketing drafts and files
a card. Marking the promo done when its card is approved needed no new hook:
`agenthooks.OnDraftOptions` / `OnDraftAnswered` (registered by the events app in
`promo_drafts.go`, called from the agents app when a drafted card is answered)
already fix the card's two choices and mark the item done in code. Approval
makes no model call. `TestMarketing_DueItemBecomesADraftAndApprovalMarksItDone`
covers trigger, draft, approval, done item and no wake end to end.

**Not on Kit:** offer letters, payroll, receipts, QuickBooks credentials and the
legacy orders file (it holds customer ids). Decide on runner-local, never-synced
files before any finance agent touches those.

## 8. Build list (on `agent-sandbox`)

1. This doc.
2. Trigger registry, `trigger_bindings`, `trigger_optins`, the poll runner and the `Settled` path from run end
   (including recovered and budget-skipped runs). Binding and opt-in tools on
   both surfaces.
3. `email.new_mail`: port the triage guarantees from the subject set, the
   per-binding triage tables, quotas in `CreateForSubject`, the opt-in UI, and
   retiring the legacy email intake.
4. `schedule` and `events.promo_due`.
5. Remove agent cron schedules, fan-out, subject sets, built-ins
   (`add_builtin_agent`, `builtin_kind`, templates, the on/off panel) and app
   trigger tools. Re-key cron health, the review digest, spend and the console
   from schedules to bindings (`cron_health.go`, `digest.go`, `web.go`,
   `web_runs.go`, `budget_start.go`). The Schedules tab becomes Triggers.
6. Routing: standing rules, the handoff list, enforcement in the task tool.
7. `run_subagent` with the guards in section 5, plus skill presets.
8. `save_to` on Square and Drive read tools.
9. Promo done on approval: already built (`agenthooks.OnDraftAnswered`), covered by an end-to-end test; no new code.
10. Rename Copywriter to Marketing.

Sonnet builds each step. Opus reviews the trigger guarantees (no lost mail, no
replayed mail, poison skip, refused bindings), the subject path, routing
enforcement and the subagent guards. `make prepush` before every commit. Never
push. Prompts go in `prompts/*.tmpl`.

## 9. Open questions

- Is there a gated send-email tool for agents? If not, Downtown Dialog's last
  step is manual.
- Graphic and PDF rendering on the runner (Chrome and fonts in the sandbox image).
- ~~Agent tools for Drive: download, replace in place~~ Built: `drive_list`,
  `drive_download` and `drive_replace` (`internal/apps/googledrive`). They use
  the workspace's Google service account (the `google_calendar` integration;
  a service account has no consent screen, so no re-consent): the Drive scope
  is requested per call, `drive.readonly` for list and download and `drive`
  only for replace, and the admin shares folders with the account's email,
  as Editor where an agent may replace. Admin-only for people, granted to an
  agent with `grant_agent_tool`. `drive_download` needs `save_to` (Sheets
  export to xlsx or csv, Docs to pdf or docx, 25 MB cap) and, like
  `drive_replace`, is refused on MCP; `drive_list` works there. `drive_replace`
  is gated and `external`, and its card goes to admins only (the replay runs as the approver and the tool is admin-only). A Google Sheet or Doc is replaced from an xlsx or docx that Drive converts in place. Its card shows the file's name, folder, current
  modified time and the new size, the approved bytes are staged when the card
  is filed (`app_drive_replace_stages`), and the upload refuses a file that
  changed in Drive since. Still open: saving a new file into a folder (only
  replace-in-place exists) and an optional Drive root in the Google
  integration form (`drive_root_folder_id`) for path-named folders.
- ~~Can Kit's Square app reach the reporting API from the server?~~ Yes: the
  Square app's `LoadReport` already calls `/reporting/v1/load` with the
  workspace's token (the `squaresales` sync uses it). The `square_sales_report`
  tool now exposes it to agents: sales per day/month/total, item mix, day of
  week by hour, discounts and comps. Admin-only for people; an agent needs a
  `grant_agent_tool` grant (AdminOnly is a rule about people, so a named agent
  passes it and its grants clamp the run; each call also checks that an admin asked for the run's work, because the results land where the task's role can read them). Not covered: taxes by jurisdiction
  (the sales view's `tax` column is the total), customer ZIPs, the draft-pour
  tap-days pull, and the catalog `modify_tax_basis` flag the sales-tax script
  joins to discounts (needs the Catalog API, not Reporting).
- QuickBooks: read first, then gated writes. Or a runner-local connector so the
  credentials never reach Kit.
- Runner-local, never-synced files for sensitive data.
