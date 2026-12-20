# Agents v2: tasks as the only trigger, plus subagents

Status: agreed design, not built yet (2026-12-20). It reworks parts of what is
already on the `agent-sandbox` branch (swarm P1–P6, sandbox R1–R4). Nothing on
the branch is released, so it changes freely. Read `docs/agent-swarm.md` and
`docs/agent-sandbox.md` first; this doc says only what changes.

## Why

Built-in agents, app-specific trigger tools and agent cron schedules made agents
something code defines. They should be things a person defines in the console
or over MCP: a charter, a model, roles, tools and skills. All the guarantees that
code gives today stay as code, but they move into **tools and sensor jobs**, not
into special agent kinds.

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
4. No manager or orchestrator agents for decisions a request, a task or a sensor
   already made. People decide through cards.
5. Predictable work is code (a sensor job or a script). An agent does only the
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

## 1. Tasks are the only thing that wakes an agent

An agent run starts only from a task:
- the task is assigned to the agent;
- someone comments on its task;
- the task's wake date arrives.

Every run therefore has a task. That gives one audit trail, one visibility rule
(the task's role), and one place for cards and comments.

**Recurring tasks.** A task can carry a recurrence and a wake date. When it is
closed, the next one is created with its own wake and due dates.
`snooze_task` already gives "wake at a date"; recurrence is the new part. Use
this for work with a fixed calendar and nobody asking for it, such as sales tax.

**Sensor jobs.** The scheduler stays, as infrastructure for code that runs with
no model call: syncs, scripts and sensors. A sensor creates a task only when
there is something to do, so an empty check costs nothing.

**Cut from the branch:**
- agent cron schedules, and per-person fan-out on them (fan-out moves into the
  mail sensor);
- built-in agents: `add_builtin_agent`, `builtin_kind`, the templates and the
  builtin on/off panel;
- app trigger tools such as `events_promo_copywriter`;
- the legacy email intake switch logic. That goes once triage is validated and
  legacy intake is retired, not before (see `agent-swarm.md` P5).

## 2. Inbox triage as a sensor plus a task

- **The mail sensor**, a scheduled job with no model call, checks each enabled
  person's mailbox every 15 minutes. It owns everything the triage code
  guarantees today:
  - the cursor, kept per agent and person;
  - Message-ID dedupe;
  - batch size and halving, and skipping a poison message after three
    failures alone, with a briefing;
  - hidden-text stripping (`internal/apps/email/visible.go`) and quoting.
- When there is new mail, the sensor opens **one triage task per person**,
  assigned to Inbox Triage. The batch is attached, and the person is set as the
  run's **subject**. This is the only place a subject is set (it stays code-only).
- Inbox Triage reads the batch. It has no external tools.

**Routing to another agent** (new). Today every task Triage creates lands in the
subject's own role.
- **When to route** is a standing instruction scoped to *the agent and the
  person* ("Downtown Dialog requests go to Marketing"). Only people write those.
  Rules that span every person are rare; don't build for them.
- **Where routing may go** is a per-person **handoff list**: the agents that
  person's mail may be routed to. The person sets it themselves, because it is
  their mail being exposed to another role. They can add only an agent they
  could assign a task to themselves, meaning one in a role they belong to.
- **The task tool enforces it.** In a subject run it refuses any target not on
  the subject's list, and a routed task carries only extracted fields (what is
  asked, the deadline, who asked), never the raw body. An injected email can
  then at worst misroute a task among agents the person already allowed.
- Before creating a routed task, Triage looks for an open task of the same kind
  and comments on it instead, so a reminder email doesn't make a duplicate.

## 3. Subagents

A subagent is a short-lived, fresh-context loop **inside one run**. It is not a
named agent: it has no identity, no tasks and no budget of its own. "Tasks are
the only bus" still holds, because nothing crosses between agents.

The tool is `run_subagent(instructions, input, tools, model, max_turns)`. It
returns the subagent's final text.

- **Tools are a subset of the parent's grants,** passed explicitly. They may
  include:
  - read tools (Square, Drive, Kit reads);
  - the sandbox tools (`bash`, `read_file`, `write_file`, `edit_file`, `glob`,
    in `internal/apps/agents/workspace_tools.go`);
  - `run_script`;
  - `load_skill` and `load_skill_file`.
- **Never allowed**, even if the parent holds them: anything that changes Kit
  state or leaves Kit. That means cards, creating or commenting on tasks,
  memory writes, and every external-effect tool.
- **Shared workspace:** the subagent works in the parent's sandbox, so the files
  it filters are there for the parent and for library scripts. The parent waits
  while it runs, so writes can't collide. Parallel subagents (later) each get
  their own subdirectory.
- **One level deep:** a subagent can't call `run_subagent`.
- **Turn cap and spend:** each call has a turn cap, and its spend counts against
  the parent run's per-run and daily budget.
- **Subject rules carry over:** the subagent sees only the input it is handed,
  and in a subject run its reads are limited exactly as the parent's are.
- **Transcript:** recorded under the parent run, and hidden from admins the same
  way when the run is about a person.
- **Resume:** decide in the build. The simplest rule is that an unfinished
  subagent call reruns from scratch when its parent resumes, which is safe
  because it has no effects outside the workspace.

**Skills drive it.** A skill's text can say "do X in a subagent". A skill can
also declare a **preset** in its metadata, with fixed instructions, tools and
model, so the agent doesn't improvise them. Reviews are just a preset: the
ai-slop-detector skill becomes the rubric for a fresh-context check that sees
only the draft. There is no `review_with_skill` tool.

**Read tools save to a file** (new). Read tools such as Square, QuickBooks and
Drive take an optional `save_to: "raw/square-2027-01.json"`. With it, the result
goes straight into the workspace and the tool returns only a short summary
(size, row count, columns). Raw data then never passes through a model, which
fixes today's QuickBooks P&L overflow. The subagent or the scripts work on the
file.

## 4. Agents for Gravity / Third Space (from `../automation`)

| Agent | Charter | Why it's separate |
|---|---|---|
| **Marketing** (rename of Copywriter) | Everything the public reads, in the house voice. Later also ads and Meta posts | Public voice, its own off switch. Split paid ad spend out only if it needs its own budget |
| **Inbox Triage** (exists) | Turn each person's mail into tasks | Reads raw untrusted input, so it holds no external tools |
| **Finance Analyst** (new) | Build the month's numbers, tie them out to the cent, put them in front of a person. Never file, pay or post | Money data needs tight roles, its own budget and its own off switch |

Rename everywhere: the agent, its charter, docs and tests. Promo drafting
becomes one of Marketing's skills.

## 5. Use cases

**Downtown Dialog (triggered by her email; Don only)**
1. The mail sensor sees new mail in Don's mailbox and opens a triage task with
   Don as the subject.
2. Triage recognises the newsletter request. Don's standing rule plus his
   handoff list let it create "Downtown Dialog: January, due the 27th" for
   Marketing, with extracted fields only. If one is open already, it comments on
   that one instead.
3. Marketing wakes on the assignment and loads its Downtown Dialog skill. It:
   - runs a subagent on a cheap model to pull the month's public events into a
     short list;
   - drafts the 75–100 words;
   - renders the graphic with a library script;
   - runs the review preset against ai-slop-detector and the format rules, and
     fixes what it flags;
   - files a decision card with the text and the graphic.
4. Don approves the card. If a gated send-email tool exists, approving sends the
   reply. Otherwise Don sends it himself. The task closes. No email means no
   entry, and that's intended.

**Colorado sales tax (recurring task)**
- "Colorado sales tax: January" is in the finance role, assigned to the Finance
  Analyst. It wakes on the 2nd and is due the 20th.
- Square and the distribution workbook are pulled with `save_to`, then the four
  `sales-tax/` stages run as library scripts. A script's "needs an answer" stop
  (exit 3) becomes a question on a card. `config.json` is a kept file.
- The card holds `return.md` with the tie-out. Don keys it into SUTS (no API) and
  pays. Closing the task creates February's.

**Month-end sales report and burn rate.** The same shape as sales tax: a
recurring task for the Finance Analyst, data pulled with `save_to`, the existing
scripts, per-month `config.json` kept files, and a card. Judgment calls such as
one-time costs and the groups narrative stay with the person.

**Commission, brew plan, wholesale refresh.** Sensor or scheduled scripts with no
model call. They open a task only on failure or stale data, and file a card or a
gated Drive write.

**Event promos.** The events sync opens a task for the role when a promo item
comes due, with a dedup key. Marketing drafts and files a card. Marking the
promo done when its card is approved needs a small generic "card resolved"
callback, because decision cards don't wake runs today.

**Not on Kit:** offer letters, payroll, receipts, QuickBooks credentials and the
legacy orders file (it holds customer ids). Kept files sync to Kit's store, so
keeping data local would need a new runner-local, never-synced file kind. Decide
that before any finance agent touches those.

## 6. Build list (on `agent-sandbox`)

1. Recurring tasks with a wake date; runs triggered only by tasks.
2. The mail sensor job (moves the triage guarantees out of the agent schedule).
3. Routing: per-person standing rules, the per-person handoff list, enforced in
   the task tool with extracted fields only.
4. Promo items opening tasks, plus the generic card-resolved callback.
5. Remove agent schedules, fan-out, built-in agents, templates and the app
   trigger tools. Update the console and MCP to match (tool parity).
6. `run_subagent` with the guards in section 3, plus skill-declared presets.
7. `save_to` on read tools.
8. Rename Copywriter to Marketing.

Who builds: Sonnet for each step, with an explicit model on every agent. Opus
reviews only:
- the mail sensor's guarantees (no lost mail, no replayed mail, poison skip);
- the subject path;
- routing enforcement;
- the subagent guards (tool subset, never-allowed list, depth, spend, subject).

`make prepush` before every commit. Never push.

## 7. Open questions

- Is there a gated send-email tool for agents? If not, Downtown Dialog's last
  step is manual.
- Graphic and PDF rendering on the runner (Chrome and fonts in the sandbox
  image).
- Agent tools for Drive: download, replace in place, save to a folder (writes
  gated).
- Can Kit's Square app reach the reporting API (`ProductMixReport`) from the
  server? Not confirmed.
- QuickBooks: read first, then gated writes. Or a runner-local connector so the
  credentials never reach Kit.
- Runner-local, never-synced files for sensitive data.
