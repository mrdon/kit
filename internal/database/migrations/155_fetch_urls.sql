-- +goose Up
-- Web addresses a person has let Kit open for them: ones they typed to Kit
-- (allowed at once) and ones on an approval card (card_id set, allowed_at
-- null until a person approves it). Only a hash is kept, since an address
-- can hold a sign-in token. card_id has no foreign key: the approval
-- outlives the card, which is purged.
CREATE TABLE fetch_urls (
    id         UUID PRIMARY KEY,
    tenant_id  UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    url_hash   TEXT NOT NULL,
    card_id    UUID,
    allowed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX fetch_urls_lookup ON fetch_urls (tenant_id, user_id, url_hash);
CREATE INDEX fetch_urls_card ON fetch_urls (tenant_id, card_id) WHERE card_id IS NOT NULL;

-- +goose Down
DROP TABLE fetch_urls;
