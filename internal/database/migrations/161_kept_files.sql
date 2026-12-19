-- +goose Up

-- Kept files (docs/agent-sandbox.md, phase R2): what agents and people
-- keep between agent runs. Bytes live in file_blobs, addressed by sha256
-- within one tenant; a file is a path in a scope with a chain of versions.

-- No cross-tenant dedupe: the key starts with the tenant.
CREATE TABLE file_blobs (
    tenant_id  UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    sha256     TEXT NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    size       BIGINT NOT NULL CHECK (size >= 0),
    bytes      BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, sha256)
);

-- scope_id is the agent's users.id (agent, agent_user), a roles.id (role)
-- or the tenant's own id (tenant). subject_user_id is set only for
-- agent_user: the person the agent keeps the file about.
CREATE TABLE files (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id          UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    scope_kind         TEXT NOT NULL CHECK (scope_kind IN ('agent', 'agent_user', 'role', 'tenant')),
    scope_id           UUID NOT NULL,
    subject_user_id    UUID REFERENCES users(id) ON DELETE CASCADE,
    path               TEXT NOT NULL CHECK (path <> ''),
    note               TEXT NOT NULL DEFAULT '',
    current_version_id UUID,
    deleted_at         TIMESTAMPTZ,
    deleted_by         UUID REFERENCES users(id) ON DELETE SET NULL,
    created_by         UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((scope_kind = 'agent_user') = (subject_user_id IS NOT NULL))
);

-- One live file per path in a scope. Deleted rows keep their history and
-- do not block the path.
CREATE UNIQUE INDEX files_live_path ON files
    (tenant_id, scope_kind, scope_id, COALESCE(subject_user_id, '00000000-0000-0000-0000-000000000000'::uuid), path)
    WHERE deleted_at IS NULL;
CREATE INDEX files_tenant_scope ON files (tenant_id, scope_kind, scope_id);

-- run_id is the agent run that wrote the version; NULL when a person did.
CREATE TABLE file_versions (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    file_id    UUID NOT NULL REFERENCES files(id) ON DELETE CASCADE,
    sha256     TEXT NOT NULL,
    size       BIGINT NOT NULL CHECK (size >= 0),
    run_id     UUID REFERENCES agent_runs(id) ON DELETE SET NULL,
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, sha256) REFERENCES file_blobs(tenant_id, sha256)
);
CREATE INDEX file_versions_file ON file_versions (tenant_id, file_id, created_at DESC);
CREATE INDEX file_versions_blob ON file_versions (tenant_id, sha256);
CREATE INDEX file_versions_run ON file_versions (tenant_id, run_id) WHERE run_id IS NOT NULL;

ALTER TABLE files
    ADD CONSTRAINT files_current_version_fk
    FOREIGN KEY (current_version_id) REFERENCES file_versions(id) ON DELETE SET NULL;

-- Wall-clock time a run held a sandbox open, for visibility. It costs
-- nothing extra in money: the runner is the tenant's own machine.
ALTER TABLE agent_runs ADD COLUMN sandbox_ms BIGINT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE agent_runs DROP COLUMN IF EXISTS sandbox_ms;
ALTER TABLE files DROP CONSTRAINT IF EXISTS files_current_version_fk;
DROP TABLE IF EXISTS file_versions;
DROP TABLE IF EXISTS files;
DROP TABLE IF EXISTS file_blobs;
