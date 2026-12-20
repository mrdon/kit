-- +goose Up

-- Triggers create tasks, tasks wake agents (docs/agent-tasks-and-subagents.md).
-- A trigger KIND is code (an app registers it); a BINDING connects one kind
-- to one agent and one role, in data.
CREATE TABLE trigger_bindings (
    tenant_id      UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    id             UUID PRIMARY KEY,
    kind           TEXT NOT NULL,
    agent_user_id  UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    -- The role that owns the tasks the binding opens.
    role_id        UUID NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
    settings       JSONB NOT NULL DEFAULT '{}',
    enabled        BOOLEAN NOT NULL DEFAULT true,
    -- What the console shows: 'ok' (last poll ran), 'refused' (the poll
    -- would not run it, last_error says why) or 'error' (the kind failed).
    status         TEXT NOT NULL DEFAULT 'ok' CHECK (status IN ('ok', 'refused', 'error')),
    last_error     TEXT NOT NULL DEFAULT '',
    last_polled_at TIMESTAMPTZ,
    created_by     UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX trigger_bindings_tenant_kind ON trigger_bindings (tenant_id, kind);
CREATE INDEX trigger_bindings_agent ON trigger_bindings (tenant_id, agent_user_id);

-- A person's own switch for a binding of a personal kind (one that reads
-- their data). A row exists only once they have chosen; no row is off.
CREATE TABLE trigger_optins (
    tenant_id  UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    binding_id UUID NOT NULL REFERENCES trigger_bindings(id) ON DELETE CASCADE,
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    enabled    BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (binding_id, user_id)
);
CREATE INDEX trigger_optins_tenant ON trigger_optins (tenant_id);

-- Which binding opened a task, so the end of a run on it can tell the
-- kind (Settled). Set only by the poll runner, never by a tool.
ALTER TABLE app_tasks
    ADD COLUMN trigger_binding_id UUID REFERENCES trigger_bindings(id) ON DELETE SET NULL,
    -- The task came from a kind that reads input anyone can write. Kept on
    -- the task itself so deleting the binding cannot lift the run-start
    -- guard against an agent holding a tool that leaves Kit.
    ADD COLUMN untrusted_input BOOLEAN NOT NULL DEFAULT false;
