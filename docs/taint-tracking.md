# Taint tracking: approval after reading strangers' text

Status: proposal, not built.

## Why

A person's own Kit session (Slack, console, scheduled job) can read an email
and, in the same run, call `web_fetch`, `post_to_channel`, `create_job` or
`save_memory` with no approval. A hostile email that talks the model round can
send data out or plant an instruction that outlives the session. Marking mail
as data makes that less likely; it does not stop it. Named agents already have
a hard rule (`mailGuard`, `untrustedRefusal`). This gives Kit's own loop one.

## The rule

Once a session has read text a stranger could have written, it is **tainted**,
and calls that send something out or change what Kit does later need a card.

**What taints.** A new `ToolMeta.Untrusted` flag (and the same on `tools.Def`),
set on: `search_emails`, `read_email`, `web_fetch`, `read_attachment`,
`read_widget_conversation`, `search_widget_conversations`. Also a tool that
returns a task with `from_mail` or `untrusted_input` set. The mark is made when
the call returns, whatever it returned.

**What then needs a card.**

| Group | Tools |
|---|---|
| Sends out | `post_to_channel` and every other `EffectExternal` tool |
| Lasts | `create_job`, `update_job`, `save_memory`, `create_rule`, `update_rule`, `create_skill`, `update_skill`, `add_skill_file` |
| No declared effect | gated too, so a new tool fails closed |

Reads, tasks, briefings and `reply_in_thread` stay free: they reach only
people who are already in the conversation or the role. That is safe only
while images and unfurls stay blocked.

**Opening web addresses is already gated, tainted or not** (built, see
`internal/tools/fetch_gate.go`; covers `web_fetch`, `set_menu_asset` and
`configure_calendar`). Kit opens an address a person typed to it or approved,
exactly as given, and up to 5 same-site links per run from such a page, but no
page links once the session has read mail. Anything else files a card. The text
of jobs, skills and rules does not count, because a model can write those.
Taint tracking could relax one case: an address Kit worked out itself, in a
session that has read nothing untrusted. A link from an email always asks.

## How it is stored and enforced

- `sessions.tainted_at` and `tainted_by` (tool name), an additive migration.
  On the session, not the run: history is replayed, so the hostile text is
  still in front of the model on the next message.
- Read once at the start of a run into `ExecContext`, and set in
  `Registry.ExecuteWithResult`, the one place every tool call goes through.
  The gate decision there gains one more reason. If saving the mark fails, the
  call returns an error instead of the text.
- Never cleared. A new thread is a new session.
- The card's banner says why: "Kit had read an email before asking for this."
- A job or follow-up queued by a tainted session starts tainted.
- Subagents share the parent's mark, both ways.
- Resolving is already closed: a model can't approve a gate card.

## Scheduled jobs

This is the part people will notice. "Summarize my inbox and post it to #ops"
runs today with nobody watching; under this rule each post waits on a card.

Proposal: a policy field, `allow_after_untrusted: ["post_to_channel"]`, which
only a person can turn on (`create_job` and `update_job` file a card when it is
set) and which is refused unless the tool's destination is pinned in
`pinned_args`. `web_fetch` can never be listed.

Existing jobs: list the ones that read mail and post, and ask each owner on a
card before the rule is switched on. No silent grandfathering.

## Not covered

- **MCP.** Kit sees single calls, not the harness's context. Reads carry the
  "this is data" line, and gated tools still need a card. The harness's own
  permission prompts are the guard there.
- **Misleading content.** A tainted session can still write a wrong summary or
  a bad task. This limits what an injection can do, not whether one happens.

## To decide

1. Should `save_memory` for a plain personal fact need a card, or only
   `feedback`? Proposed: only `feedback` and shared scopes, since facts are
   shown as "background, not instructions".
2. Is `allow_after_untrusted` worth having, or should such jobs always ask?
3. Should Slack history (`get_slack_messages`) taint? Proposed: only for
   channels shared with another workspace.

## Order of work

1. Flag, migration, marking, logging only: see how often the gate would fire.
2. Interactive sessions.
3. Scheduled jobs, after owners have answered.
