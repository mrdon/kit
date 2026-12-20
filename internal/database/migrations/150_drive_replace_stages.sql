-- +goose Up
-- What a gated drive_replace card approves: the exact bytes of the file the
-- agent built, captured when the card is made. The sandbox is gone or
-- changed by the time someone approves, so the upload reads these rows, not
-- the workspace. data is cleared once the upload is done; the row stays as
-- the record (and the dedupe for a retried approval).
CREATE TABLE app_drive_replace_stages (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    file_id       TEXT NOT NULL,
    file_name     TEXT NOT NULL,
    mime_type     TEXT NOT NULL,
    modified_time TEXT NOT NULL,
    size          BIGINT NOT NULL,
    sha256        TEXT NOT NULL,
    data          BYTEA,
    card_id       UUID,
    uploading_token UUID,
    uploading_at  TIMESTAMPTZ,
    applied_token UUID,
    result        TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX app_drive_replace_stages_card ON app_drive_replace_stages (tenant_id, card_id) WHERE card_id IS NOT NULL;
CREATE INDEX app_drive_replace_stages_tenant_created
    ON app_drive_replace_stages (tenant_id, created_at);

-- +goose Down
DROP TABLE app_drive_replace_stages;
