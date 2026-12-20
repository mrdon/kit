-- +goose Up

-- Sandbox phase R3: surviving deploys and runner drops
-- (docs/agent-sandbox.md, section 2). Additive.

-- Which Kit process drives a session, as a lease with an expiry: after a
-- deploy the new process takes a session over only once the old one has
-- released it or stopped renewing. pending_* names the one command that
-- was in flight, so its result can be fetched from the runner's outbox
-- once and never run again.
ALTER TABLE sandbox_sessions
    ADD COLUMN owner_id         TEXT,
    ADD COLUMN owner_expires_at TIMESTAMPTZ,
    ADD COLUMN detached_at      TIMESTAMPTZ,
    ADD COLUMN pending_req_id   TEXT,
    ADD COLUMN pending_req_hash TEXT;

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

-- +goose Down
DROP TABLE IF EXISTS app_agent_workspaces;
DROP INDEX IF EXISTS sandbox_sessions_open_run;
ALTER TABLE sandbox_sessions
    DROP COLUMN IF EXISTS owner_id,
    DROP COLUMN IF EXISTS owner_expires_at,
    DROP COLUMN IF EXISTS detached_at,
    DROP COLUMN IF EXISTS pending_req_id,
    DROP COLUMN IF EXISTS pending_req_hash;
