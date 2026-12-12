-- +goose Up

-- The menu board's seasonal decoration: a string of lights or bunting along
-- the top edge of the wall.
--
-- mode is 'auto' to follow the calendar (winter lights in December, hearts
-- the week before Valentine's Day, and so on), 'off' for none, or a theme's
-- key to show that one now whatever the date. No row means 'auto'.
CREATE TABLE app_menu_decor (
    tenant_id  UUID PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    mode       TEXT NOT NULL DEFAULT 'auto',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- +goose Down
DROP TABLE IF EXISTS app_menu_decor;
