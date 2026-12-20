-- +goose Up

-- Sandbox runners and kept files (docs/agent-sandbox.md, phases R1-R3).
--
-- A runner is a kit-runner process on a machine the tenant owns. It holds
-- an ed25519 key; Kit holds the public half. The tenant, name, labels and
-- session limit are set here by Kit when an admin creates a registration
-- token, never by the runner. Presence lives in Redis; last_seen_at is a
-- durable echo written at most once a minute.
--
-- A row starts "pending": public_key is NULL until the runner redeems the
-- single-use registration token named by registration_token_id.
CREATE TABLE runners (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id             UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name                  TEXT NOT NULL,
    hostname              TEXT NOT NULL DEFAULT '',
    public_key            BYTEA,
    labels                TEXT[] NOT NULL DEFAULT '{}',
    max_sessions          INT NOT NULL DEFAULT 2 CHECK (max_sessions BETWEEN 1 AND 64),
    version               TEXT NOT NULL DEFAULT '',
    registration_token_id UUID REFERENCES api_tokens(id) ON DELETE SET NULL,
    registered_at         TIMESTAMPTZ,
    last_seen_at          TIMESTAMPTZ,
    revoked_at            TIMESTAMPTZ,
    created_by            UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_runners_tenant ON runners(tenant_id);
CREATE UNIQUE INDEX idx_runners_tenant_live_name ON runners(tenant_id, name) WHERE revoked_at IS NULL;

-- One row per sandbox session, the durable record beside the live state on
-- the runner. run_id is the agent_runs row; NULL for sessions with no run.
CREATE TABLE sandbox_sessions (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id         UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    run_id            UUID,
    runner_id         UUID NOT NULL REFERENCES runners(id) ON DELETE CASCADE,
    image_version     TEXT NOT NULL DEFAULT '',
    expires_at        TIMESTAMPTZ NOT NULL,
    last_acked_req_id TEXT,
    status            TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'closed', 'lost', 'expired')),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    closed_at         TIMESTAMPTZ,
    -- Which Kit process drives a session, as a lease with an expiry: after
    -- a deploy the new process takes a session over only once the old one
    -- has released it or stopped renewing. pending_* names the one command
    -- that was in flight, so its result can be fetched from the runner's
    -- outbox once and never run again.
    owner_id          TEXT,
    owner_expires_at  TIMESTAMPTZ,
    detached_at       TIMESTAMPTZ,
    pending_req_id    TEXT,
    pending_req_hash  TEXT
);

CREATE INDEX idx_sandbox_sessions_tenant ON sandbox_sessions(tenant_id);
CREATE INDEX idx_sandbox_sessions_runner_open ON sandbox_sessions(runner_id) WHERE status = 'open';
CREATE INDEX sandbox_sessions_open_run ON sandbox_sessions (tenant_id, run_id) WHERE status = 'open';

-- What an agent run's workspace was loaded from: the sandbox session it
-- is in and the version of each kept file it started with. Sync-back
-- compares against these, so they must outlive the Kit process that
-- loaded them for a resumed run to save with the same checks.
CREATE TABLE app_agent_workspaces (
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    run_id        UUID NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
    session_id    TEXT NOT NULL,
    base          JSONB NOT NULL DEFAULT '{}',
    opened_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Set when a Kit process shutting down saved this workspace and let
    -- go of the run for the next process to resume.
    handed_off_at TIMESTAMPTZ,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, run_id)
);

-- Registration tokens are api_tokens rows of a new kind. They are single
-- use and never authenticate a request: LookupAPIToken skips the kind.
ALTER TABLE api_tokens DROP CONSTRAINT IF EXISTS api_tokens_kind_check;
ALTER TABLE api_tokens
    ADD CONSTRAINT api_tokens_kind_check CHECK (kind IN ('session', 'mcp', 'device', 'runner_registration'));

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

-- Kept files: what agents and people keep between agent runs. Bytes live
-- in file_blobs, addressed by sha256 within one tenant; a file is a path
-- in a scope with a chain of versions.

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
    -- A note is read by every agent that can see the file, and it is not
    -- versioned: record who wrote the one that is there.
    note_by            UUID REFERENCES users(id) ON DELETE SET NULL,
    note_at            TIMESTAMPTZ,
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
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    file_id       UUID NOT NULL REFERENCES files(id) ON DELETE CASCADE,
    sha256        TEXT NOT NULL,
    size          BIGINT NOT NULL CHECK (size >= 0),
    run_id        UUID REFERENCES agent_runs(id) ON DELETE SET NULL,
    created_by    UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Retention is measured from when a version stopped being the current
    -- one, not from when it was written: a file last changed a year ago
    -- and overwritten today must keep its year-old version for the full
    -- window.
    superseded_at TIMESTAMPTZ,
    FOREIGN KEY (tenant_id, sha256) REFERENCES file_blobs(tenant_id, sha256)
);
CREATE INDEX file_versions_file ON file_versions (tenant_id, file_id, created_at DESC);
CREATE INDEX file_versions_blob ON file_versions (tenant_id, sha256);
CREATE INDEX file_versions_run ON file_versions (tenant_id, run_id) WHERE run_id IS NOT NULL;
CREATE INDEX file_versions_superseded ON file_versions (tenant_id, superseded_at)
    WHERE superseded_at IS NOT NULL;

-- files and file_versions reference each other, so the pointer to the
-- current version is added once both exist.
ALTER TABLE files
    ADD CONSTRAINT files_current_version_fk
    FOREIGN KEY (current_version_id) REFERENCES file_versions(id) ON DELETE SET NULL;

-- +goose Down
ALTER TABLE tenants DROP CONSTRAINT IF EXISTS tenants_slug_not_runner;
ALTER TABLE files DROP CONSTRAINT IF EXISTS files_current_version_fk;
DROP TABLE IF EXISTS file_versions;
DROP TABLE IF EXISTS files;
DROP TABLE IF EXISTS file_blobs;
DROP TABLE IF EXISTS app_agent_workspaces;
DROP TABLE IF EXISTS sandbox_sessions;
DROP TABLE IF EXISTS runners;
DELETE FROM api_tokens WHERE kind = 'runner_registration';
ALTER TABLE api_tokens DROP CONSTRAINT IF EXISTS api_tokens_kind_check;
ALTER TABLE api_tokens
    ADD CONSTRAINT api_tokens_kind_check CHECK (kind IN ('session', 'mcp', 'device'));
