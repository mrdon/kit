-- +goose Up

-- The typed link from a draft task to the promo item it is for. When the
-- decision card the agent drafted on that task is approved, the events
-- app marks this item done itself; nothing about which item, or whether
-- to mark it, comes from the model.
CREATE TABLE app_event_promo_drafts (
    tenant_id   UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    task_id     UUID PRIMARY KEY REFERENCES app_tasks(id) ON DELETE CASCADE,
    event_id    UUID NOT NULL REFERENCES app_events(id) ON DELETE CASCADE,
    channel_id  UUID NOT NULL REFERENCES app_event_channels(id) ON DELETE CASCADE,
    step_key    TEXT NOT NULL,
    -- The answer to the draft's card, once someone has given one.
    answer      TEXT NOT NULL DEFAULT '',
    answered_by UUID REFERENCES users(id) ON DELETE SET NULL,
    answered_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX app_event_promo_drafts_item
    ON app_event_promo_drafts (tenant_id, event_id, channel_id, step_key);

-- +goose Down
DROP TABLE IF EXISTS app_event_promo_drafts;
