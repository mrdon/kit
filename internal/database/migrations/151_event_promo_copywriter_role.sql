-- +goose Up

-- The role whose people approve promo drafts was stored by name, so
-- renaming the role quietly broke the setting. Store the role itself;
-- role_name stays as the name it had when it was set, for rows written
-- before this column.
ALTER TABLE app_event_promo_copywriter
    ADD COLUMN IF NOT EXISTS role_id UUID REFERENCES roles(id) ON DELETE CASCADE;

UPDATE app_event_promo_copywriter c
   SET role_id = r.id
  FROM roles r
 WHERE r.tenant_id = c.tenant_id AND lower(r.name) = lower(c.role_name) AND c.role_id IS NULL;

-- +goose Down
ALTER TABLE app_event_promo_copywriter DROP COLUMN IF EXISTS role_id;
