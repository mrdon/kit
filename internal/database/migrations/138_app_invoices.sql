-- +goose Up

-- The invoices app is a thin client of a separate invoicing core: the core
-- owns customers, invoices, payments, approvals and their audit trail. Kit
-- keeps only what it needs to present the core's acts in Slack and the card
-- stack -- never a copy of the money or of anyone's permissions.

-- Cards Kit posted for something the core told it about, keyed by the core's
-- reference ("approval:<approval id>", "awaiting:<invoice id>"), so a later
-- webhook can find and close the card. The row is claimed before the card
-- is created (card_id NULL), which is what stops the synchronous
-- pending_approval answer and the approval.requested webhook from both
-- posting a card for the same approval.
--
-- origin_* is the Slack thread the request came from, when Kit made it, so
-- the decision can be reported back where the person asked.
CREATE TABLE app_invoices_cards (
    tenant_id         UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ref               TEXT NOT NULL,
    card_id           UUID,
    invoice_id        TEXT NOT NULL DEFAULT '',
    approval_url      TEXT NOT NULL DEFAULT '',
    summary           TEXT NOT NULL DEFAULT '',
    requester_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    origin_channel    TEXT NOT NULL DEFAULT '',
    origin_thread_ts  TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    closed_at         TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, ref)
);

CREATE INDEX idx_app_invoices_cards_invoice
    ON app_invoices_cards (tenant_id, invoice_id) WHERE invoice_id <> '';

-- Webhook event ids already handled. The core retries a delivery with the
-- same event id until it gets a 2xx, so a retry after a slow answer must be
-- acknowledged without acting twice.
CREATE TABLE app_invoices_webhook_events (
    tenant_id   UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    event_id    TEXT NOT NULL,
    event_type  TEXT NOT NULL,
    received_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, event_id)
);

-- +goose Down
DROP TABLE IF EXISTS app_invoices_webhook_events;
DROP TABLE IF EXISTS app_invoices_cards;
