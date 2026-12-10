# invoices: Kit as a client of the invoicing core

Kit carries invoicing requests from Slack (and Kit's MCP) to a separate
invoicing core, acting as the Slack user who asked. The core owns customers,
invoices, payments, policy, approvals and the audit log. Kit never decides
who may do what, never computes a total, never caches a permission and never
approves anything. Refusals are relayed with the core's remedy; approvals
become a card that links to the core's own approval page.

## What the core must have

1. An **`api_key` integration for Kit**, installed by an owner, whose ceiling
   includes **`identity.assert`** (Kit asserts the acting Slack user) plus
   whatever Kit should be able to do (e.g. `invoice.read`, `invoice.draft`,
   `invoice.issue`, `invoice.deliver`, `customer.read`, `customer.write`,
   `payment.read`, `payment.record`, `payment.apply`, `document.request`,
   `approval.read`, `setup.read`). Leave out void, refund and price writes.
2. An **API key** issued for that integration (`inv_key_…`).
3. A **Slack identity** (`add_principal_identity`, provider `slack`) on every
   core user who will use Kit, so the core can map Kit's Slack ids to users.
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

Then make sure the **Invoices** app is enabled on the Apps page. The tools
appear for every person in the workspace once the core is connected; the core
decides per request what each of them may do.

No new environment variables. The app uses Kit's `ENCRYPTION_KEY` (secrets at
rest) and `BASE_URL` (batch-PDF download links).

## How it works

- **Identity.** Every call sends the integration key plus
  `Invoices-Acting-User-Provider: slack`, `Invoices-Acting-User: <slack id>`,
  `Invoices-Agent: kit/slack-chat | kit/mcp | kit/scheduler | kit/webhooks` and
  `Invoices-Agent-Kind` (`headless` for the scheduler and webhooks).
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
