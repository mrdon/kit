# Agent swarm vs the market (researched 2026-12-19)

A comparison kept for future work. Nothing here is planned yet.
Prices are indicative; see the caveat at the end.

## Where Kit is at or ahead

- **Approvals follow tool risk class** (read / internal / external). Agents never
  approve their own cards.
- **Memory authority is split.** Only people write standing instructions; agents
  can't write tenant memory. Letta, by contrast, lets agents rewrite shared memory
  blocks.
- **Inbox triage fits Meta's "Rule of Two"**: untrusted input plus private data,
  but no external action.
- **Runs about one person hide transcript and summary from admins.** No competitor
  found does this.
- **Config versions with restore**, and a review digest that proposes changes but
  never applies them.
- **Per-person schedule fan-out.**
- **The customer-hosted runner** matches the shape Anthropic ships for Claude Managed
  Agents self-hosted sandboxes: an outbound-only worker pulling queued work.

## Ideas worth borrowing (ranked)

1. **Grader pass before a draft reaches a person.** Managed Agents "outcomes" grade
   each iteration against a rubric. For Kit: one Haiku check for the Copywriter
   against a rubric stored on the agent, then one revision before the card is filed.
2. **Per-run budget cap** alongside the daily one (Managed Agents, Lindy).
3. **A responsible human "sponsor" on each agent**, with admins briefed when that
   person leaves (Microsoft Entra Agent ID).
4. **Replay before applying a charter change.** Re-run recent non-personal tasks and
   show before/after (OpenAI trace grading). Same idea as `preview_agent_change`.
5. **Tag agent-written memory notes with the run that wrote them**, and list them in
   the weekly review for pruning.

Already covered, so nobody re-proposes them:

- The sandbox has no network, so no egress allowlist is needed.
- Gate cards answered after a deploy resume.

## Build vs buy

- **Keep our sandbox.** Hosted sandboxes (E2B, Daytona, Modal) break "customer data
  stays on customer machines". They could be a second tier for customers without a
  machine.
- **Don't adopt Temporal yet.**
- **Claude Managed Agents: not now.** It is in beta, not zero-data-retention
  eligible, and we'd lose per-tenant tool gating and the Slack surface.
- **Observability products** (LangSmith, Datadog LLM Observability) could beat our
  review tab. Only for non-personal runs, and behind a flag.
- **Keep our memory model.**

## Pricing ideas

- **Meter per action, not per token.** Salesforce Agentforce is about $0.10 per
  action via Flex Credits. Copilot Studio is $0.01 per credit, with an agent action
  costing 5 credits.
- **Split the platform fee from pass-through model cost** (Relevance AI). This fits
  the per-tenant API key.
- **Pooled seat credits with per-person caps** (Lindy).
- **Outcome pricing** exists for support agents (Sierra, Decagon) but needs a clear
  definition of success.
- **Show "typical cost per task" per agent.** Microsoft publishes a usage estimator.

## Caveat

Prices are indicative. Not verified from primary sources: Lindy plan tiers,
Sierra/Decagon rates, the LangSmith run fee, exact Daytona and Modal rates.

## Sources

- https://platform.claude.com/docs/en/managed-agents/overview
- https://platform.claude.com/docs/en/managed-agents/self-hosted-sandboxes
- https://platform.claude.com/docs/en/managed-agents/define-outcomes
- https://docs.lindy.ai/account-billing/credits.md
- https://relevanceai.com/docs/get-started/pricing.md
- https://www.salesforce.com/blog/flex-credits/
- https://learn.microsoft.com/microsoft-copilot-studio/requirements-messages-management
- https://learn.microsoft.com/entra/agent-id/agent-identities
- https://ai.meta.com/blog/practical-ai-agent-security/
- https://docs.temporal.io/ai/cookbook/human-in-the-loop-python
- https://developers.openai.com/api/docs/guides/agents/guardrails-approvals
- https://e2b.dev/docs/pricing
- https://letta.com/blog/memory-blocks
