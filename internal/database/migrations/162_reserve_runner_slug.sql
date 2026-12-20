-- +goose Up
-- /runner/... is the sandbox runner protocol, so no workspace may have the
-- slug "runner" (models.reservedSlugs already refuses it in code). The
-- reserved list in the database is the CHECK from migration 016, which
-- predates the runner; this adds the one name beside it.
--
-- Migrations run at boot, before the health check. If some workspace
-- already holds the slug, adding the constraint would fail and Kit would
-- not start, so in that case it is left out and the rule stays in code
-- only. The workspace keeps working at the paths it has.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM tenants WHERE slug = 'runner') THEN
        RAISE NOTICE 'a workspace has the slug "runner": not adding tenants_slug_not_runner';
    ELSE
        ALTER TABLE tenants ADD CONSTRAINT tenants_slug_not_runner CHECK (slug <> 'runner');
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
ALTER TABLE tenants DROP CONSTRAINT IF EXISTS tenants_slug_not_runner;
