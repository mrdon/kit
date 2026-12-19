---
name: gated-tools-guide
description: "How to add a gated tool to Kit (like send_email, future edit_doc) and how the decision-card approval mechanism works end-to-end. Covers DefaultPolicy, the approval.Token ceremony, handler idempotency via resolve_token, shadow-path discipline, client preview components, and testing. Use when adding or modifying any tool whose side effects need human approval before execution."
---

# Gated tools in Kit

A gated tool's call is intercepted by `tools.Registry.Execute` and wrapped in a decision card the user approves. Only after approval does the handler run — via the same registry, with an unforgeable `approval.Token` on ctx. This is the **single enforcement point** for dangerous-tool authorization in Kit.

## Concept model

```
agent → Registry.Execute(send_email, args)
       → Def.DefaultPolicy == PolicyGate
       → approval.FromCtx(ctx) → (no token)
       → createGateCard(tenant, user, tool, args) → card {id} created
       → returns "HALTED: send_email requires human approval. Decision card {id}..."
       → agent short-circuits turn, tells user "I've queued that for your review"

(user reviews in PWA, optionally revises via chat, taps Approve)

PWA → HTTP POST /api/v1/stack/items/cards/decision/{id}/action {option_id: approve}
     → CardService.ResolveDecision
        → re-checks PolicyLookup + is_gate_artifact (tamper defense)
        → flips card to 'resolving' with deadline + resolve_token, commits
        → ToolExecutor: approval.WithToken(ctx, Mint(cardID, resolveToken))
        → Registry.Execute(send_email, args)
          → Def.DefaultPolicy == PolicyGate
          → approval.FromCtx(ctx) → (token present)
          → dispatches Def.Handler
            → handler dedupes by resolveToken, runs SMTP, returns message-id
        → captures result, flips card to 'resolved' with resolved_tool_result
```

The authoring session (if any) gets a `decision_resolved` event with a truncated tool_result so the workflow resumes with context.

## When to gate

Gate (set `DefaultPolicy: tools.PolicyGate`):
- Operations with irreversible side effects visible to third parties where the user should ALWAYS review — regardless of agent judgment: `send_email`.
- Operations that modify external systems and can't be reasoned about per-call: `edit_doc`, `edit_spreadsheet`, `move_file`.
- Any operation with meaningful cost or reputational risk where "the agent got it right this time" isn't a safe default.

Do NOT gate (keep `PolicyAllow`):
- Reads (`find_user`, `list_todos`, `get_decision_tool_result`).
- Internal-only writes the user can trivially undo (`create_todo`, `update_memory`).
- Idempotent state-syncing operations.
- Actions where per-call agent judgment IS appropriate — Slack sends, todo creation on command, task scheduling. The agent can still escalate individual calls via `require_approval` (see next section).

When in doubt, leave it `PolicyAllow`. The agent can voluntarily gate any call via the universal `require_approval` input param below — that's the common path for "this time I want the user to verify."

## Caller-gated tools: the universal `require_approval` input param

Every registered tool's input schema gets an optional `require_approval: boolean` field auto-injected by `Registry.Register`. When the agent passes `require_approval: true`, `Registry.ExecuteWithResult` treats the call exactly like a PolicyGate call without an approval token: mints a decision card, returns HALTED, and on user approval re-runs the handler with the token on ctx.

This is the main channel for "agent decides per-call" gating. Use it instead of `create_decision` when you just want a yes/no checkpoint on a specific call — the payload stays in its natural schema (no wrapping in `tool_name` + `tool_arguments`).

**To opt a tool out** (for cases where the flag is nonsensical), set `DenyCallerGate: true` on the Def. The registry then:
- skips injecting `require_approval` into the schema (model doesn't see the knob)
- ignores it if somehow passed at execute time

Today only `reply_in_thread` opts out — it's the live in-session reply; gating breaks the conversational loop. A new tool should only opt out when gating literally cannot work (e.g. session-bound replies where there's no meaningful "approve" shape).

Handlers for PolicyAllow tools that might be caller-gated must still handle the approval-token path when present: dedupe by `approval.Token.ResolveToken()` against a side-effect table so a stuck-resolving sweep retry doesn't double-execute. When no token is on ctx (direct call, not approved), the handler can skip the dedupe lookup — there's no retry machinery for un-gated calls.

`PolicyGate` is still the right choice for tools where the user should review EVERY call regardless of agent judgment. `require_approval` is the common path for "the agent should decide."

## Registering a gated tool

Minimum change to add `send_email` as a `PolicyGate` tool:

```go
// in internal/tools/mailer.go (or wherever)
func registerMailerTools(r *tools.Registry) {
    r.Register(tools.Def{
        Name:          "send_email",
        Description:   "Send an email to a list of recipients. Subject and body support markdown.",
        DefaultPolicy: tools.PolicyGate, // <- the one-line change that gates it
        Schema: /* JSON schema for {to, subject, body, ...} */,
        Handler: sendEmailHandler,
    })
}
```

Handler contract:

```go
func sendEmailHandler(ec *tools.ExecContext, input json.RawMessage) (string, error) {
    // By the time we get here, Registry.Execute has already verified
    // approval.FromCtx(ec.Ctx) is populated. Extract the resolve
    // token — it's the idempotency key.
    _, resolveToken, _ := approval.FromCtx(ec.Ctx)

    var args SendEmailArgs
    _ = json.Unmarshal(input, &args)

    // MANDATORY: check the dedupe table first. If this resolve_token
    // has already sent, return the cached result without re-sending.
    // The scheduler's stuck-resolving sweep can requeue a wedged
    // card; without dedupe the tool runs twice.
    if prior, ok := db.LookupSentEmail(ec.Ctx, resolveToken); ok {
        return prior.MessageID, nil
    }

    msgID, err := mailer.send(ec.Ctx, args) // package-private or guarded
    if err != nil {
        return "", err
    }
    _ = db.RecordSentEmail(ec.Ctx, resolveToken, msgID)
    return msgID, nil
}
```

## Shadow-path discipline (non-negotiable)

The registry gate protects callers that go through `tools.Registry.Execute`. It does NOT protect against direct calls to the underlying dangerous operation. A future developer calling `mailer.Send(ctx, ...)` from another package would bypass the gate entirely.

**Pick one of two patterns for every PolicyGate tool:**

1. **Package-private operation.** The dangerous function is lowercase, in its own package, with the tool handler as the only caller:
   ```go
   // internal/mailer/mailer.go
   package mailer
   func send(ctx context.Context, args Args) (string, error) { ... }
   ```
   Nothing outside `internal/mailer` can import `send`. If another caller needs email, they add a `PolicyAllow` wrapper or go through the registry.

2. **Self-guarded operation.** The function is exported but guards itself on ctx:
   ```go
   // internal/mailer/mailer.go
   func Send(ctx context.Context, args Args) (string, error) {
       guard.RequireApproval(ctx) // panics if ctx lacks the marker
       // ... real send ...
   }
   ```
   The `guard` ctx-key marker is set only when `Registry.Execute` dispatches a PolicyGate handler. Direct calls from other packages and from MCP panic; only the registry path works.

Pick whichever fits; do not leave a public, unguarded service function alongside a gated tool.

See `CLAUDE.md` for the repo-wide rule.

## Client preview component

Every gated tool needs a preview in the PWA so users see the action before approving. Add `web/app/src/kinds/tool_previews/<tool_name>.tsx`:

```tsx
import type { ToolPreviewProps } from './index';

type SendEmailArgs = { to: string[]; subject: string; body: string };

export function SendEmailPreview({ args }: ToolPreviewProps) {
  const a = args as SendEmailArgs;
  return (
    <div className="tool-preview tool-preview--email">
      <div><strong>To:</strong> {a.to.join(', ')}</div>
      <div><strong>Subject:</strong> {a.subject}</div>
      <pre>{a.body}</pre>
    </div>
  );
}
```

Register in `web/app/src/kinds/tool_previews/index.tsx`:

```ts
toolPreviews['send_email'] = SendEmailPreview;
```

Without a dedicated preview, the card falls back to `JsonPreview` (a collapsed `<details>` JSON view). Fine for MVP of a narrow tool; required for user-facing gated tools.

## Authoring-agent guidance (creating gated cards)

Agents can create decision cards that gate a concrete tool call via `create_decision`:

```
create_decision(
  title: "Email reply to Jim",
  context: "Jim emailed about last week's lunch. I drafted a short thank-you.",
  options: [
    {
      option_id: "send",
      label: "Send",
      tool_name: "send_email",
      tool_arguments: {
        to: ["jim@acme.com"],
        subject: "Great lunch, thanks!",
        body: "Hi Jim, …",
      },
      // prompt is POST-execution follow-up work
      prompt: "after sending, mark the 'reply to Jim' todo complete",
    },
    { option_id: "skip", label: "Skip" },
  ],
  recommended_option_id: "send",
  priority: "medium",
)
```

For PolicyGate tools the agent can also just call the tool directly — `Registry.Execute` auto-creates an equivalent card. Explicit `create_decision` lets you customize title/body/prompt for richer context.

## Named agents: forced gates, role scope, and who may approve

A named agent's run (`internal/apps/agents`) goes through the same gate, with four differences.

- **Every external tool is gated, whatever its `DefaultPolicy`.** The agent's grants compile to a `models.Policy`: `AllowedTools` is the grants plus `load_skill`, `load_skill_file` and `finish_task_run` (not the rest of `models.InfrastructureTools`: an agent must never hold `resolve_decision` or `revise_decision_option`), and `ForceGate` is every granted tool whose `ToolMeta.Effect` is `external`. A `read` or `internal` tool never files a card. A tool with no declared `Effect` cannot be granted at all, so a new tool is unavailable to agents until someone classifies it. If you classify a `PolicyGate` tool, it must be `external` (`TestCatalog_EffectsAgreeWithGatePolicies` fails otherwise).
- **The card is scoped to the task's role.** `ExecContext.GateRoleScopes` (set from `JobContext.GateRoleScopes`) becomes the gate card's role scopes, so the people who own the task approve what the agent does for it. Left empty, a gate card stays tenant-wide as before. Only the agents run path sets it.
- **Skip resumes the run too.** A run halts as `waiting_decision` and nothing else will wake it, so `ExecContext.GateResumeOnSkip` gives the Skip option a prompt. A prompt-only option with an origin job appends `decision_resolved` and requeues that job, exactly like Approve; the prompt text is never run. Cards from every other path keep a silent Skip.
- **The approved call posts as the agent.** The call still runs as the approver, but `buildResolveToolExecutor` asks `agents.PersonaForCard` for the Slack client: when the card's origin job is an `agent_task`, it is the bot under that agent's name and icon, so an approved `post_to_channel` reads as the agent's. Any other card gets the plain client.

**An agent can never resolve or edit a decision card.** `ResolveDecision` refuses any `Caller.AgentUser` with `ErrAgentCannotResolve` before it looks at the card, and `ReviseDecisionOption` and `Update` (on a decision card) refuse with `ErrAgentCannotEdit`. Do not add another entry point that skips these: an agent that can approve can approve its own outbound calls, and one that can revise can point someone else's approval at its own arguments or hang a prompt on it that runs as the approver.

**Cards an agent drafts (`create_decision`) are not gate cards** (`internal/apps/cards/agent_cards.go`):

- The model's `role_scopes` are ignored; the card is scoped to the task's role, like a gate card.
- An option's `tool_name` must be a tool in the run's `ForceGate`, checked at creation and again at approval (`jobPermits`, which for an `agent_task` job is `ForcesGate`, not the laxer `IsAllowed`).
- The card carries the run's job but **not its session**, so answering it never requeues the job: only a gate card resumes a run. Its option prompt never becomes a job owned by the approver either. The answer is written to the run's task as a comment by the person who answered (`cards.SetAgentAnswerHook`), and the ordinary comment wake takes it from there.

**Taking things away cancels what is pending.** Revoking a tool cancels the agent's pending cards that call it and rewrites the policy on its live runs' jobs; disabling or deleting the agent cancels all its pending cards (`cards.CancelPendingForJobs`). A run that was waiting on a cancelled card fails with a note on its task. A run waiting on a card is also expired by the agents app (`agents.expire_approvals`) after 7 days: the card is cancelled, the run fails as "approval expired" and the task is blocked. Closing the task cancels its pending cards the same way, including a gate card filed by a run that was still working when the task closed.

## What NEVER to do

1. **Never construct an `approval.Token`** and call `WithToken` outside `CardService.ResolveDecision` (one legitimate call site, grep-enforced).
2. **Never add a non-registry entry point** to a PolicyGate operation. No MCP handler that bypasses `tools.Registry.Execute`, no helpers in other packages that duplicate the tool logic.
3. **Never claim the action happened** when you see a tool_result starting with `HALTED:`. Tell the user you've queued it.
4. **Never populate `tool_arguments`** on an option with unsanitized third-party content without wrapping in `<untrusted>` tags for the chat-revision LLM. (The chat path's `buildCardSystemSuffix` already does this.)
5. **Never remove `is_gate_artifact` validation** from `ResolveDecision`. The re-check is the only thing catching post-creation tamper.
6. **Never forget handler-side `resolve_token` dedupe** for a PolicyGate tool with side effects. The scheduler sweep can requeue a wedged card — without dedupe, that re-runs the tool.
7. **Never let a named agent resolve a card**, and never mark a tool that leaves Kit as `read` or `internal`: its `Effect` is what forces the gate for agents.

## Testing checklist

For every new gated tool:

- Unit: `Registry.Execute` with no approval token returns `HaltedPrefix` output and does not invoke the handler.
- Unit: `Registry.Execute` with approval token dispatches the handler.
- Unit: handler is idempotent on repeated `resolve_token` — second call returns cached result without side effect.
- Integration: `CardService.CreateDecision` with this tool_name stamps `is_gate_artifact = true`.
- Integration: `ResolveDecision` refuses a card where `is_gate_artifact = false` and tool_name points at your gated tool (simulated tamper via direct DB UPDATE).
- Client: preview component renders with representative args.

See `internal/apps/cards/gated_tools_test.go` for the full test pattern (uses `internal/tools/testgated`'s `_test_gated_echo` stand-in).

## A gated delete with other ways in

`clear_anthropic_key` deletes a row that generic code can also delete (the console's "remove integration", `models.DeleteIntegration`). Making the operation package-private wasn't possible, so it is guarded where it happens: `internal/llmkeys` registers `models.GuardIntegrationDelete("anthropic", ...)`, which every delete of that provider's rows passes through.

The guard does not trust an approval token for being there: `approval.Mint` and `approval.WithToken` are exported, so any code can make one. It looks the token up. The delete goes ahead only if the token's card is, right now, a gate card of the same tenant, for `clear_anthropic_key`, in state `resolving`, with that resolve token. Only `cards.ResolveDecision` leaves a card like that, after an admin approved it. A forged token, a pending card, another tool's card and another tenant's card are all refused (`TestClearKey_AForgedApprovalDeletesNothing`).

The other surfaces never run the tool. The MCP handler and the console's Disconnect button (`TypeSpec.RequestDelete`) both file the same gate card and report that approval is waiting; the card is scoped to admins (`GateCardPreview.RoleScopes`). See `internal/apps/anthropickey/tools.go`.

## Debugging pointers

- **Card stuck in `resolving` forever.** Scheduler sweep runs every 60s — past `resolving_deadline` it flips back to `pending` with `last_error` set. If the sweep isn't running: check scheduler logs for "periodic sweep failed"; manual recovery is a SQL `UPDATE app_cards SET state='pending' WHERE id=$1` + clear `resolving_deadline` / `resolve_token`.
- **Card refused at resolve time with "not a gate artifact".** Either the tool was PolicyAllow at creation and later promoted (the card needs recreating), or someone tampered with `tool_name` post-hoc. Check `app_card_decisions.is_gate_artifact`.
- **"HALTED:" appearing to the user.** System-prompt rule + `executeTools` short-circuit should prevent this. If seen, the agent's system prompt lost the rule — check `internal/agent/context.go`'s `buildSystemPrompt` output.
- **Double-send.** Check the handler's dedupe table; `resolve_token` must be persisted BEFORE the side effect. The sweep can legitimately cause a retry on a card that appeared wedged but actually succeeded.
- **Session events for audit.** `list_sessions` MCP tool + `get_session_events` reveal the `decision_resolved` event (truncated tool_result) and every `tool_results` block from the agent's turn. Full result lives on `app_card_decisions.resolved_tool_result` (fetch via `get_decision_tool_result(card_id)`).

## Key files

- `internal/tools/registry.go` — `Policy`, `Def.DefaultPolicy`, `Registry.Execute` policy dispatch.
- `internal/tools/approval/approval.go` — the unforgeable `Token`.
- `internal/apps/cards/service.go` — `CreateDecision` stamps `is_gate_artifact`, `ResolveDecision` re-checks + runs tool + records result, `ReviseDecisionOption` narrow revise path.
- `internal/apps/cards/db_mutate.go` — `sweepStuckResolvingCards` recovery.
- `internal/agent/loop.go` — `executeTools` short-circuits on `HaltedPrefix`; `internal/agent/history.go` — `rebuildHistory` renders the `decision_resolved` event.
- `internal/apps/agents/catalog.go` — `compilePolicy` turns an agent's grants into `AllowedTools` + `ForceGate`; `internal/apps/cards/service_gate.go` — `GateRoleScopes` / `GateResumeOnSkip` on the card.
- `internal/chat/chat.go` — `buildCardSystemSuffix` surfaces options with `<untrusted>` wrapper for chat-revise; `DropGatedTools: true` drops gated tools from the chat registry.
- `web/app/src/kinds/cards_decision.tsx` + `web/app/src/kinds/tool_previews/` — PWA preview dispatch + resolving-state UI.
- `internal/tools/testgated/` — test-only `_test_gated_echo` stand-in tool.
- `internal/apps/cards/gated_tools_test.go` — full-loop integration tests.
