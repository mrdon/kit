-- +goose Up

-- Named, single-job agents that run Kit tasks (docs/agent-swarm.md, P1).
--
-- An agent is a users row with is_agent set, plus one agent_profiles row.
-- Its role membership (user_roles) is its data scope, so every existing
-- role filter and app_tasks.assignee_user_id work for it unchanged.
-- users.slack_user_id is NOT NULL, so an agent carries a synthetic
-- 'agent:<uuid>' there; it never has a Slack account of its own.
ALTER TABLE users ADD COLUMN is_agent BOOLEAN NOT NULL DEFAULT false;

-- The agent's name is users.display_name, unique among a tenant's agents.
CREATE UNIQUE INDEX users_agent_name_unique
    ON users (tenant_id, lower(display_name)) WHERE is_agent;

CREATE TABLE agent_profiles (
    tenant_id         UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id           UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    -- The charter: what this agent is for and how it works.
    description       TEXT NOT NULL DEFAULT '',
    -- A provider:model reference, e.g. 'anthropic:sonnet'.
    default_model     TEXT NOT NULL DEFAULT 'anthropic:sonnet',
    icon_emoji        TEXT NOT NULL DEFAULT '',
    enabled           BOOLEAN NOT NULL DEFAULT true,
    max_turns_per_run INTEGER NOT NULL DEFAULT 20 CHECK (max_turns_per_run > 0),
    max_runs_per_task INTEGER NOT NULL DEFAULT 5 CHECK (max_runs_per_task > 0),
    daily_budget_usd  NUMERIC(10, 2) NOT NULL DEFAULT 5.00 CHECK (daily_budget_usd >= 0),
    created_by        UUID REFERENCES users(id) ON DELETE SET NULL,
    -- Soft delete: the users row stays so task history keeps its author.
    deleted_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX agent_profiles_tenant ON agent_profiles (tenant_id);

-- Tools an admin granted to an agent. No approval column: whether a call
-- needs approval comes from the tool's effect, not from the grant.
CREATE TABLE agent_tools (
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    agent_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    tool_name     TEXT NOT NULL,
    granted_by    UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (agent_user_id, tool_name)
);
CREATE INDEX agent_tools_tenant ON agent_tools (tenant_id);

-- Where an agent replies (the Slack thread the work was asked in) and the
-- run's subject user, carried from the task into every run on it.
ALTER TABLE app_tasks
    ADD COLUMN origin_slack_channel   TEXT,
    ADD COLUMN origin_slack_thread_ts TEXT,
    ADD COLUMN on_behalf_of           UUID REFERENCES users(id) ON DELETE SET NULL;

-- The audit index of agent runs. The transcript itself stays in
-- session_events under session_id, whose sessions.user_id is the agent.
CREATE TABLE agent_runs (
    id                 UUID PRIMARY KEY,
    tenant_id          UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    agent_user_id      UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    task_id            UUID REFERENCES app_tasks(id) ON DELETE SET NULL,
    job_id             UUID REFERENCES jobs(id) ON DELETE SET NULL,
    session_id         UUID REFERENCES sessions(id) ON DELETE SET NULL,
    trigger            TEXT NOT NULL CHECK (trigger IN ('task', 'comment', 'cron', 'code')),
    requested_by       UUID REFERENCES users(id) ON DELETE SET NULL,
    on_behalf_of       UUID REFERENCES users(id) ON DELETE SET NULL,
    model              TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL CHECK (status IN (
                           'queued', 'running', 'waiting_decision', 'completed',
                           'stopped_limit', 'failed', 'skipped_budget', 'skipped_runs')),
    input_tokens       BIGINT NOT NULL DEFAULT 0,
    output_tokens      BIGINT NOT NULL DEFAULT 0,
    cache_read_tokens  BIGINT NOT NULL DEFAULT 0,
    cache_write_tokens BIGINT NOT NULL DEFAULT 0,
    cost_usd           NUMERIC(12, 6) NOT NULL DEFAULT 0,
    -- Which Anthropic key paid: 'global' until tenants bring their own (P4).
    key_source         TEXT NOT NULL DEFAULT 'global',
    key_suffix         TEXT NOT NULL DEFAULT '',
    summary            TEXT NOT NULL DEFAULT '',
    error              TEXT NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at         TIMESTAMPTZ,
    -- Stamped each time the run halts on an approval card; the expiry
    -- sweep measures the 7 days from here.
    waiting_since      TIMESTAMPTZ,
    finished_at        TIMESTAMPTZ,
    -- A wake (a comment, a reassignment) that arrived while this run held
    -- the task's one live slot. Cleared when the run next starts a stretch,
    -- because it reads the task then; otherwise a follow-up run is queued
    -- when this one ends.
    wake_requested_at  TIMESTAMPTZ,
    wake_requested_by  UUID REFERENCES users(id) ON DELETE SET NULL
);
CREATE INDEX agent_runs_agent ON agent_runs (tenant_id, agent_user_id, created_at DESC);
CREATE INDEX agent_runs_job ON agent_runs (tenant_id, job_id);
-- One live run per task: a second wake while one is queued, running or
-- waiting on a card is refused rather than run alongside it.
CREATE UNIQUE INDEX agent_runs_one_live_per_task
    ON agent_runs (tenant_id, task_id)
    WHERE task_id IS NOT NULL AND status IN ('queued', 'running', 'waiting_decision');

-- +goose Down
DROP TABLE IF EXISTS agent_runs;
ALTER TABLE app_tasks
    DROP COLUMN IF EXISTS on_behalf_of,
    DROP COLUMN IF EXISTS origin_slack_thread_ts,
    DROP COLUMN IF EXISTS origin_slack_channel;
DROP TABLE IF EXISTS agent_tools;
DROP TABLE IF EXISTS agent_profiles;
DROP INDEX IF EXISTS users_agent_name_unique;
ALTER TABLE users DROP COLUMN IF EXISTS is_agent;
