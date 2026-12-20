# Agents

An agent is a named AI teammate with one job: a copywriter, an inbox triager, whatever
your team needs. An admin sets each one up with its own instructions, roles and tools.
People then give it work the way they would give work to a colleague, and anything it
wants to send outside Kit waits for a person to approve it.

Every tool named below works the same in Slack ("@Kit create an agent called…") and
over MCP.

## What an agent is

- **A member of the workspace.** It has a name, an optional emoji, and roles. It sees
  the tasks, skills and memories of its roles and nothing else. It can never be an
  admin.
- **A charter.** A few paragraphs saying what it is for and how it should work. It
  reads the charter on every run.
- **A list of tools.** It can use only the tools an admin granted it.
- **Limits.** How long one run may go on, how many times it may try one task, and how
  much it may spend in a day.

An agent does not chat. It works in **runs**: a run starts when the agent is given a
task (or its schedule comes round), does the work, and ends with a summary.

## Creating one

Admins only.

1. `create_agent` with a `name` and a `description` (the charter). Optional: `model`
   (`anthropic:haiku`, `anthropic:sonnet` (the default) or `anthropic:opus`),
   `icon_emoji`, `home_channel`, and the limits below.
2. `set_agent_roles` to put it in the teams it works for. It can be handed work only
   by people who share a role with it (admins can always hand it work).
3. `grant_agent_tool` once per tool. `get_agent` with `show_grantable` lists what can
   be granted and which of those need approval.

`update_agent` changes any of it; `enabled: false` stops the agent taking new work and
cancels its pending approval cards. `delete_agent` retires it. `list_agents` shows who
there is.

For the two built-in agents, `add_builtin_agent` does all three steps at once (see
below).

## Giving it work

- **In Slack**, start a message to Kit with the agent's name: "@Kit Copywriter, two
  Instagram posts for Friday's trivia". Or just ask Kit, and it hands the request to
  the right agent. Each thing you ask for becomes its own task.
- **Anywhere else**, assign a task to the agent, or use `handoff`.
- **Reply in the thread** when the agent is waiting on you: the reply becomes a
  comment on the task and the agent picks it up.

The agent's answer is a comment on the task, and the task comes back to whoever asked
(or goes to whoever the agent names).

## Tools and approvals

Every grantable tool is one of three kinds:

- **Read** (look something up) and **internal** (change something inside Kit, like
  commenting on a task): the agent just does it.
- **External** (anything that leaves Kit: sending an email, posting to a channel):
  the agent's run pauses and a card goes to the people in the task's role. Approve
  and it is sent under the agent's name; decline and the agent is told no. A card
  nobody answers expires after seven days.

An agent can also put a **draft** in front of people with a decision card. A draft
card never sends anything by itself.

An agent can never approve its own cards, or anyone else's.

## Home channel

An agent only posts in a Slack thread it was asked in. For work that did not start in
Slack (a task assigned in the console, a schedule), an admin can give it a
`home_channel` with `update_agent`. Without one it reports on the task and nowhere
else. Kit never guesses a channel from a role.

## Schedules

An agent can also work on a schedule instead of a task.

- `schedule_agent` with `agent`, `cron_expr` (minute, hour, day of month, month, day
  of week, in the workspace's timezone) and `instructions` (what to do each time).
- `list_agent_schedules` shows them, and when each last ran and next will.
- `update_agent_schedule` with the `schedule_id` changes the timing or instructions,
  pauses it (`paused: true`), resumes it (`paused: false`) or deletes it
  (`delete: true`). Pausing lets a run that is already going finish.

A scheduled run starts within three minutes of its time. A time missed while Kit was
down is not made up. A time is skipped if the last run from the same schedule is still
going. The run's summary is kept on the run (`list_agent_runs`), since there is no
task to comment on.

A schedule can run **once per person** in a named group (`subjects`). Each of those
runs is about that one person: it can use their mailbox and what the agent remembers
about them, and nobody else's. One person's slow or failed run does not hold up the
others. `list_agent_schedules` names the groups there are; today that is
`email_intake`, the people who have turned on email intake.

## Memory

- An agent reads the memories of its roles and the workspace, and its own notes.
- It can save notes for itself, and for a role it works in. It cannot write to the
  workspace's memory or to the everyone role, and it cannot set a standing
  instruction for a team: only people do that.
- **What it remembers about you.** An agent that works on your behalf keeps its notes
  about you apart: only that agent sees them, only in a run about you. Ask Kit "what
  do you remember about me?" to see them, and tell it to change or forget any of
  them. Nobody else, admins included, can read them.
- **Standing instructions.** Tell Kit "from now on, Copywriter should never mention
  prices" and the agent has that in front of it on every run.

## The built-in agents

Both are off until an admin turns them on, and both can be turned off again without
losing anything.

### Copywriter (events promo drafts)

The events app keeps a promo list: what should go out on which channel before each
event. With the Copywriter on, Kit opens a task for each item as it comes due, the
Copywriter drafts the copy, and the draft arrives as a card for the team to approve.

Turn it on:

1. `add_builtin_agent` with `kind: copywriter` and `roles` (the team that owns promo,
   say `marketing`). This creates the agent with its charter and tools. It does
   nothing yet.
2. `events_promo_copywriter` with `agent: Copywriter` and `role: marketing`. From the
   next sync (twice an hour) each due promo item gets one draft.

On the card, **Approve and mark done** marks the promo item done, in your name.
**Decline** leaves it due on the promo list for a person to do. The Copywriter does
not post anything: you copy the approved text to where it goes. One draft is made per
promo item; a recurring item gets a new one each time it comes due again.

Turn it off: `events_promo_copywriter` with `off: true`. No new drafts are asked for,
the promo list works exactly as it did before, and cards already filed can still be
answered. Turn it back on with step 2.

### Inbox Triage (email intake)

Kit's email intake reads the mailboxes of people who turned it on (Tasks settings) and
turns mail that needs action into tasks. Inbox Triage does the same job as a named
agent, one run per person, with its own memory of what each person wants ignored.

Turn it on:

1. `add_builtin_agent` with `kind: inbox_triage`. It does nothing yet.
2. `schedule_agent` with `agent: Inbox Triage`, `subjects: email_intake`,
   `cron_expr: 6,21,36,51 * * * *` and `instructions: Triage the new mail.`

From then on the original intake stops reading this workspace's mailboxes and the
agent reads them instead. Nothing is read twice and nothing is replayed: the agent
starts from where the original intake had got to, and a mailbox that was never
scanned starts from now. Each person's own intake schedule still decides how often
their mailbox is read; the agent's schedule is how often Kit checks who is due.

What is different from the original intake:

- Every new message is handled, however many arrive between runs (40 per run, oldest
  first, until it has caught up).
- A message sent to several people is triaged once for the workspace.
- Hidden text in a message (comments, invisible characters, text styled not to show)
  is removed before the agent sees it, and long messages are cut.
- Tasks go in the person's primary role, assigned to them. Someone in more than one
  team who has not picked a primary role gets no tasks until they pick one; the
  agent's briefing says so.
- It cannot send, reply or post. It has no tool for it.
- **You can teach it.** Cancel a task it made and give a reason (`cancel_task` with
  `reason`, or tell Kit "cancel that, I never read these"). Kit asks whether to
  ignore similar mail from now on. Say yes and the agent has that rule in front of it
  on every later run about you, and only you.
- An admin can see that a run happened, its summary and what it cost
  (`list_agent_runs`, `get_agent_run`), but not what it read: the full record of a
  run about a person opens only for that person.

Turn it off: `update_agent_schedule` with the `schedule_id` and `paused: true` (or
`delete: true`), or `update_agent` with `enabled: false`. The original intake takes
over again from where the agent had got to. Turning it back on is the reverse, and
again nothing is replayed.

## Limits and budgets

Set per agent with `create_agent` or `update_agent`:

| Setting | Default | What it does |
|---|---|---|
| `max_turns_per_run` | 20 | A run that reaches it stops and says where it got to. |
| `max_runs_per_task` | 5 | After that many tries the task is blocked for a person. |
| `daily_budget_usd` | 5 | Estimated spend per day. Past it, new runs are refused until tomorrow. |

Scheduled runs count against the daily budget and the turn limit. `max_runs_per_task`
does not apply to them, since there is no task; instead a schedule never has two runs
going at once for the same person. While an agent is over budget its scheduled work
waits: for Inbox Triage that means mail is picked up the next day, not lost.

`list_agent_runs` shows each run's status, cost and summary. The cost is an estimate
from list prices.

## Steps for the workspace owner

1. Decide whose Anthropic account pays. By default Kit's does; `set_anthropic_key`
   puts the workspace on its own key (see the user guide).
2. Make sure the Kit Slack app has the `chat:write.customize` permission, so agents
   post under their own names. Without it their posts still arrive, as Kit.
3. Create agents, or add a built-in one, and give each the smallest set of roles and
   tools that does the job.
4. Give an agent a home channel only if it should post about work that did not start
   in Slack, and invite Kit to that channel.
5. Watch `list_agent_runs` for the first few days and adjust the charter and limits.
