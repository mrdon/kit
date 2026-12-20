-- +goose Up

-- How an approval was asked for ("Kit chat", "MCP"): shown on the card,
-- and needed again when the card is checked at approval time.
ALTER TABLE script_versions ADD COLUMN requested_via TEXT NOT NULL DEFAULT '';

-- Version references carry the tenant, so a script can only ever point at
-- (and a run only ever name) a version of its own tenant. A replaced
-- draft is deleted, so the draft pointer clears itself.
ALTER TABLE script_versions ADD CONSTRAINT script_versions_tenant_id_key UNIQUE (tenant_id, id);
ALTER TABLE scripts
    ADD CONSTRAINT scripts_approved_version_fk FOREIGN KEY (tenant_id, approved_version_id)
        REFERENCES script_versions (tenant_id, id),
    ADD CONSTRAINT scripts_draft_version_fk FOREIGN KEY (tenant_id, draft_version_id)
        REFERENCES script_versions (tenant_id, id) ON DELETE SET NULL (draft_version_id);
ALTER TABLE script_runs
    ADD CONSTRAINT script_runs_version_fk FOREIGN KEY (tenant_id, version_id)
        REFERENCES script_versions (tenant_id, id) ON DELETE SET NULL (version_id);

-- The resolve token of the confirmation card that created a script job,
-- so a card whose resolve is retried creates the job once.
ALTER TABLE script_jobs ADD COLUMN resolve_token UUID;
CREATE UNIQUE INDEX script_jobs_resolve_token_idx ON script_jobs (tenant_id, resolve_token) WHERE resolve_token IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS script_jobs_resolve_token_idx;
ALTER TABLE script_jobs DROP COLUMN IF EXISTS resolve_token;
ALTER TABLE script_runs DROP CONSTRAINT IF EXISTS script_runs_version_fk;
ALTER TABLE scripts DROP CONSTRAINT IF EXISTS scripts_draft_version_fk;
ALTER TABLE scripts DROP CONSTRAINT IF EXISTS scripts_approved_version_fk;
ALTER TABLE script_versions DROP CONSTRAINT IF EXISTS script_versions_tenant_id_key;
ALTER TABLE script_versions DROP COLUMN IF EXISTS requested_via;
