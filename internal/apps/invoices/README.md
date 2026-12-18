# invoices: Kit as a client of the invoicing core

Kit carries invoicing requests from Slack (and Kit's MCP) to a separate
invoicing core, acting as the person who asked: with their own OAuth
connection once they have connected, or (the fallback) by vouching for
their Slack id. The core owns customers,
invoices, payments, policy, approvals and the audit log. Kit never decides
who may do what, never computes a total, never caches a permission and never
approves anything. Refusals are relayed with the core's remedy; approvals
become a card that links to the core's own approval page.

## What the core must have

1. **Kit as an OAuth app** (per-user connect, the preferred path). Nothing to
   register by hand: Kit identifies itself with a Client ID Metadata Document
   at `https://<kit>/oauth/invoices/client.json` (public client, PKCE, one
   redirect URI `https://<kit>/oauth/invoices/callback`). The first time
   anyone connects, the core creates a pending app; an **owner installs it
   with a ceiling** (a preset: read, draft, operate, owner), either by
   connecting themselves or from the core's Integrations page. Then **each
   person connects once** and picks, on the core's consent page, what Kit
   may do for them within that ceiling and their role. Sessions last up to
   the core's session limit (30 days by default); after that the person
   connects again.
2. An **`api_key` integration for Kit**, installed by an owner, for the
   fallback and background work. Its ceiling includes **`identity.assert`**
   (Kit asserts the owner's Slack id for background work, and people's for
   the fallback; keep it even after everyone has connected) plus
   whatever Kit should be able to do (e.g. `invoice.read`, `invoice.draft`,
   `invoice.issue`, `invoice.deliver`, `customer.read`, `customer.write`,
   `payment.read`, `payment.record`, `payment.apply`, `document.request`,
   `approval.read`, `setup.read`). Leave out void, refund and price writes.
   An **API key** issued for it (`inv_key_…`).
3. A **Slack identity** (`add_principal_identity`, provider `slack`) on every
   core user who uses the fallback, and on the owner (background work).
4. A **webhook subscription** to Kit's receiver for the tenant:
   `https://<kit host>/<workspace slug>/apps/invoices/webhook`, events `*`
   (or at least the `approval.*`, `invoice.*`, `payment.*` and
   `customer.document_uploaded` events). Keep the signing secret (`inv_whsec_…`).

## Setting up a tenant in Kit

An admin opens the console's **Integrations** page, picks **Invoicing core**
and fills in:

| Field | Stored | Notes |
|---|---|---|
| Core URL | config | e.g. `https://invoices.example.com` |
| Integration API key | encrypted (primary token) | `inv_key_…` |
| Webhook signing secret | encrypted (secondary token) | `inv_whsec_…`; without it every webhook is rejected |
| Owner's Slack user id | config | who Kit acts for with no person in the loop: the daily digest and approver lookups for webhooks |
| Notification channel id | config, optional | where invoice and payment events are posted |
| Act for people who haven't connected | config, `yes` (default) or `no` | `no`: an unconnected person gets their connect link and nothing is sent |

Then make sure the **Invoices** app is enabled on the Apps page. The tools
appear for every person in the workspace once the core is connected; the core
decides per request what each of them may do.

No new environment variables. The app uses Kit's `ENCRYPTION_KEY` (secrets and
people's tokens at rest) and `BASE_URL` (batch-PDF download links, the OAuth
client id and redirect URI). Kit must be on https for the core to fetch its
metadata document; a local Kit on `http://localhost` registers itself through
the core's Dynamic Client Registration instead (stored per core in
`app_invoices_oauth_clients`).

## Each person connects once

- **Start.** A person asks Kit to connect (`invoices_connect` gives the link),
  or follows the link any invoices tool gives an unconnected person:
  `https://<kit>/<workspace>/apps/invoices/connect`, behind Kit's login. Kit
  makes a PKCE verifier and a state (`<tenant id>.<random>`), stores the flow
  (verifier encrypted, state hashed, the Kit user, a hash of a browser cookie
  scoped to `/oauth/invoices/`) and sends them to the core's
  `/oauth/authorize` with `resource=<core>/v1`, `scope=invoices
  offline_access`, `agent=kit`.
- **Core.** The person logs in to the core and consents. A non-owner whose
  workspace hasn't installed Kit sees "an owner must approve"; once an owner
  installs it they connect again.
- **Callback.** `/oauth/invoices/callback` (exact match) claims the flow once
  (a replayed callback finds it used), checks the cookie is the starting
  browser's, checks `iss` is the core it was sent to, and exchanges the code
  with the verifier. The tokens are stored encrypted in
  `app_invoices_user_tokens` (one row per tenant and user); a previous
  connection is revoked at the core.
- **Calls.** With a connection, every call sends `Authorization: Bearer
  <their access token>` and no acting-user or agent headers (the core refuses
  them on an OAuth token). The core's audit shows the person, Kit's OAuth
  agent and `asserted: false`. Kit's surface is in the request id
  (`X-Request-Id: kit.slack-chat.<random>`, `kit.mcp.…`, `kit.scheduler.…`),
  which the core records with every audit event.
- **Refresh.** An access token lasts an hour. Kit refreshes it a minute early
  under a per-user lock (and a row lock, across processes), so a burst of
  tool calls makes one refresh: the core rotates refresh tokens and treats a
  second use of an old one as theft, revoking the whole session. A 401 from
  the core gets one fresh token and one retry. `invalid_grant` (revoked,
  past the session limit, reuse detected) deletes the connection and the
  person is asked to connect again; Kit never silently switches them to the
  asserted fallback mid-conversation.
- **Disconnect.** `invoices_disconnect` revokes the refresh token at the
  core's `/oauth/revoke` (ending the session and its access tokens) and
  deletes the row. People can also revoke Kit on the core's Connections page.
- **Fallback.** Not connected and the workspace allows it: the asserted path
  below. Not allowed: the tool answers with the person's connect link and
  sends nothing. When everyone has connected, set the switch to `no`. Keep
  `identity.assert` in the api_key integration's ceiling: the background
  work below still asserts the owner's Slack id, and the digest and webhook
  approver lookups fail without it.

## Background work (no person in the loop)

The daily digest and the webhook approver lookups still act as the configured
owner through the api_key integration (`kit/scheduler`, `kit/webhooks`,
headless), asserting the owner's Slack id, whatever the fallback switch says.
The core can bind an API key to a headless agent grant (`issue_api_key` with
`grant_id`), which would let Kit act as its own read-only agent instead, but
the core's web UI can't issue such a key yet (logged in the core's
`docs/dogfood/findings.md`). Scheduled agent jobs act for the person who owns
them, with their connection when they have one.

## Why Kit can't approve

Kit only links to the core's approval page; the approval card's one option
dismisses it. Deciding an approval needs a web session on the core that
logged in within the last 15 minutes by default (design §6.4; the core's
approval_freshness_minutes): approving is the moment a
person proves it is them, so it can't be delegated to the agent that asked.
Neither an OAuth token nor Kit's API key can decide one, and delegated relay
(`approval.relay`) is not built.

## How it works

- **Identity (fallback).** A call for someone who hasn't connected sends the
  integration key plus `Invoices-Acting-User-Provider: slack`,
  `Invoices-Acting-User: <slack id>`,
  `Invoices-Agent: kit/slack-chat | kit/mcp | kit/scheduler | kit/webhooks` and
  `Invoices-Agent-Kind` (`headless` for the scheduler and webhooks). Connected
  people's calls carry their own token instead (above).
- **Calls.** Every operation goes through `POST /v1/ops/{name}` with its input
  as the JSON body. Writes carry an `Idempotency-Key` derived from
  (tenant, Kit session or MCP user + 10-minute bucket, operation, canonical
  input, optional `request_ref`), so a repeated tool call replays instead of
  issuing twice. Retries happen only on transient failures and reuse the key.
- **Tools.** Generated from `schemas/core_ops.json`, a snapshot of the core's
  `GET /v1/operations` input schemas. Refresh it with
  `schemas/refresh.sh <core url>` when the core changes an operation Kit uses.
- **Approvals.** A `pending_approval` answer (HTTP 202) or an
  `approval.requested` webhook posts one decision card for the approver(s)
  (found through `list_principals`' Slack identities), DMs them the link, and
  records the Slack thread the request came from. `approval.decided` closes
  the card and reports back in that thread. The card's only option dismisses
  it; there is no delegated approval.
- **Webhooks.** `Invoices-Signature: t=<unix>,v1=<hex>` (HMAC-SHA256 over
  `<t>.<body>`), 5-minute tolerance, dedupe on the event id. Unknown event
  types are acknowledged and ignored.
- **Digest.** `invoices.attention_digest` (08:40 tenant time) calls
  `list_attention` as the owner through the headless scheduler agent and posts
  a briefing card.
