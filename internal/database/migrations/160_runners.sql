-- +goose Up

-- Sandbox runners (docs/agent-sandbox.md, phase R1).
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
-- the runner. run_id is the agent_runs row once that table exists (no FK
-- yet: the swarm track owns it); NULL for sessions with no run.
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
    closed_at         TIMESTAMPTZ
);

CREATE INDEX idx_sandbox_sessions_tenant ON sandbox_sessions(tenant_id);
CREATE INDEX idx_sandbox_sessions_runner_open ON sandbox_sessions(runner_id) WHERE status = 'open';

-- Registration tokens are api_tokens rows of a new kind. They are single
-- use and never authenticate a request: LookupAPIToken skips the kind.
ALTER TABLE api_tokens DROP CONSTRAINT IF EXISTS api_tokens_kind_check;
ALTER TABLE api_tokens
    ADD CONSTRAINT api_tokens_kind_check CHECK (kind IN ('session', 'mcp', 'device', 'runner_registration'));

-- +goose Down
DELETE FROM api_tokens WHERE kind = 'runner_registration';
ALTER TABLE api_tokens DROP CONSTRAINT IF EXISTS api_tokens_kind_check;
ALTER TABLE api_tokens
    ADD CONSTRAINT api_tokens_kind_check CHECK (kind IN ('session', 'mcp', 'device'));
DROP TABLE IF EXISTS sandbox_sessions;
DROP TABLE IF EXISTS runners;
