-- +goose Up

-- Library scripts (docs/agent-sandbox.md, phase R4): Python that people,
-- scheduled jobs and other agents run in a sandbox, and only after a
-- person has approved the exact version.

-- scope_id is the agent's users.id (agent), a roles.id (role) or the
-- tenant's own id (tenant). A script with no row here is in no scope:
-- there is no "unscoped" script, and a scope the caller is not in is
-- invisible.
--
-- approved_version_id and approved_sha256 are the pin: what runs is that
-- version, and only while its content still hashes to that value. They
-- are written by the approval path alone.
CREATE TABLE scripts (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id           UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name                TEXT NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9_-]{0,62}$'),
    scope_kind          TEXT NOT NULL CHECK (scope_kind IN ('agent', 'role', 'tenant')),
    scope_id            UUID NOT NULL,
    status              TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'approved', 'retired')),
    approved_version_id UUID,
    approved_sha256     TEXT NOT NULL DEFAULT '',
    draft_version_id    UUID,
    created_by          UUID REFERENCES users(id) ON DELETE SET NULL,
    retired_by          UUID REFERENCES users(id) ON DELETE SET NULL,
    retired_at          TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, scope_kind, scope_id, name),
    UNIQUE (tenant_id, id)
);

-- A version is written once and never changed: source and spec (the
-- description, schemas, declared inputs and outputs, and the sample, as
-- canonical JSON) are what sha256 covers. card_id and review_sha256 tie
-- a version to the one approval card Kit built for it.
CREATE TABLE script_versions (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    script_id     UUID NOT NULL,
    version       INT NOT NULL CHECK (version > 0),
    source        TEXT NOT NULL,
    spec          TEXT NOT NULL,
    sha256        TEXT NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    created_by    UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    card_id       UUID,
    review_sha256 TEXT NOT NULL DEFAULT '',
    requested_by  UUID REFERENCES users(id) ON DELETE SET NULL,
    approved_by   UUID REFERENCES users(id) ON DELETE SET NULL,
    approved_at   TIMESTAMPTZ,
    resolve_token UUID,
    -- How an approval was asked for ("Kit chat", "MCP"): shown on the
    -- card, and needed again when the card is checked at approval time.
    requested_via TEXT NOT NULL DEFAULT '',
    UNIQUE (tenant_id, script_id, version),
    CONSTRAINT script_versions_tenant_id_key UNIQUE (tenant_id, id),
    FOREIGN KEY (tenant_id, script_id) REFERENCES scripts(tenant_id, id) ON DELETE CASCADE
);
CREATE INDEX script_versions_script ON script_versions (tenant_id, script_id, version DESC);

-- Version references carry the tenant, so a script can only ever point at
-- (and a run only ever name) a version of its own tenant. A replaced
-- draft is deleted, so the draft pointer clears itself. Added here
-- because scripts and script_versions reference each other.
ALTER TABLE scripts
    ADD CONSTRAINT scripts_approved_version_fk FOREIGN KEY (tenant_id, approved_version_id)
        REFERENCES script_versions (tenant_id, id),
    ADD CONSTRAINT scripts_draft_version_fk FOREIGN KEY (tenant_id, draft_version_id)
        REFERENCES script_versions (tenant_id, id) ON DELETE SET NULL (draft_version_id);

-- One row per run, started before anything executes. script_id is NULL
-- for a built-in script, which has no row in scripts; builtin names it.
-- args and output_summary are clipped, and left empty for a run made in
-- an agent run that had a subject user.
CREATE TABLE script_runs (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id      UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    script_id      UUID,
    builtin        TEXT NOT NULL DEFAULT '',
    script_name    TEXT NOT NULL,
    version_id     UUID,
    sha256         TEXT NOT NULL DEFAULT '',
    trigger        TEXT NOT NULL CHECK (trigger IN ('person', 'agent_run', 'job', 'sample')),
    run_by         UUID REFERENCES users(id) ON DELETE SET NULL,
    agent_run_id   UUID REFERENCES agent_runs(id) ON DELETE SET NULL,
    job_id         UUID REFERENCES jobs(id) ON DELETE SET NULL,
    args           TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'ok', 'failed')),
    exit_code      INT,
    duration_ms    BIGINT NOT NULL DEFAULT 0,
    output_summary TEXT NOT NULL DEFAULT '',
    error          TEXT NOT NULL DEFAULT '',
    started_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at    TIMESTAMPTZ,
    FOREIGN KEY (tenant_id, script_id) REFERENCES scripts(tenant_id, id) ON DELETE CASCADE,
    CONSTRAINT script_runs_version_fk FOREIGN KEY (tenant_id, version_id)
        REFERENCES script_versions (tenant_id, id) ON DELETE SET NULL (version_id)
);
CREATE INDEX script_runs_tenant_started ON script_runs (tenant_id, started_at DESC);
CREATE INDEX script_runs_script ON script_runs (tenant_id, script_id, started_at DESC);
CREATE INDEX script_runs_running ON script_runs (tenant_id) WHERE status = 'running';

-- A scheduled script: the jobs row (job_type 'script', lane 'function')
-- plus what to run and where its output goes. consecutive_failures is
-- what the "three in a row" alert counts.
CREATE TABLE script_jobs (
    tenant_id            UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    job_id               UUID PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,
    script_id            UUID,
    builtin              TEXT NOT NULL DEFAULT '',
    args                 TEXT NOT NULL DEFAULT '{}',
    output               TEXT NOT NULL DEFAULT '{}',
    consecutive_failures INT NOT NULL DEFAULT 0,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- The resolve token of the confirmation card that created a script
    -- job, so a card whose resolve is retried creates the job once.
    resolve_token        UUID,
    CHECK ((script_id IS NULL) <> (builtin = '')),
    FOREIGN KEY (tenant_id, script_id) REFERENCES scripts(tenant_id, id) ON DELETE CASCADE
);
CREATE INDEX script_jobs_script ON script_jobs (tenant_id, script_id);
CREATE UNIQUE INDEX script_jobs_resolve_token_idx ON script_jobs (tenant_id, resolve_token) WHERE resolve_token IS NOT NULL;

-- +goose Down
DROP TABLE IF EXISTS script_jobs;
DROP TABLE IF EXISTS script_runs;
DROP TABLE IF EXISTS script_versions CASCADE;
DROP TABLE IF EXISTS scripts;
