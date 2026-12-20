-- +goose Up

-- The review loop for named agents (docs/agent-swarm.md, section 9):
-- what an agent was configured as over time, what its runs led to, and
-- the periodic digest that proposes changes for a person to decide on.

-- Every change to an agent's configuration writes one row: the whole
-- configuration after the change, who made it and what moved. Version 1
-- is the agent as created. Restoring an old version writes a new row.
-- The configuration in force for a run is the newest version written
-- before the run started; nothing is stamped on the run.
CREATE TABLE agent_config_versions (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id      UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    agent_user_id  UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    version        INTEGER NOT NULL CHECK (version > 0),
    -- The configuration as JSON: name, charter, model, limits, roles,
    -- tools and schedules (agents.ConfigSnapshot).
    config         JSONB NOT NULL,
    -- One line saying what changed from the version before.
    summary        TEXT NOT NULL DEFAULT '',
    note           TEXT NOT NULL DEFAULT '',
    -- Where the change was made: kit, mcp, console, restore, system.
    source         TEXT NOT NULL DEFAULT '',
    changed_by     UUID REFERENCES users(id) ON DELETE SET NULL,
    -- The version a restore copied, when this row is a restore.
    restored_from  INTEGER,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, agent_user_id, version)
);
CREATE INDEX agent_config_versions_at
    ON agent_config_versions (tenant_id, agent_user_id, created_at DESC);

-- Agents that exist already get their present configuration as version 1.
INSERT INTO agent_config_versions (tenant_id, agent_user_id, version, config, summary, source)
SELECT p.tenant_id, p.user_id, 1,
    jsonb_build_object(
        'name', COALESCE(u.display_name, ''),
        'charter', p.description,
        'model', p.default_model,
        'icon_emoji', p.icon_emoji,
        'home_channel', p.home_channel,
        'enabled', p.enabled,
        'max_turns_per_run', p.max_turns_per_run,
        'max_runs_per_task', p.max_runs_per_task,
        'daily_budget_usd', p.daily_budget_usd::float8,
        'roles', COALESCE((
            SELECT jsonb_agg(r.name ORDER BY r.name)
            FROM user_roles ur
            JOIN roles r ON r.id = ur.role_id AND r.tenant_id = ur.tenant_id
            WHERE ur.tenant_id = p.tenant_id AND ur.user_id = p.user_id), '[]'::jsonb),
        'tools', COALESCE((
            SELECT jsonb_agg(t.tool_name ORDER BY t.tool_name)
            FROM agent_tools t
            WHERE t.tenant_id = p.tenant_id AND t.agent_user_id = p.user_id), '[]'::jsonb),
        'schedules', COALESCE((
            SELECT jsonb_agg(jsonb_build_object(
                'id', j.id,
                'name', j.description,
                'cron_expr', j.cron_expr,
                'instructions', COALESCE(j.config->>'instructions', ''),
                'subjects', COALESCE(j.config->>'subjects', ''),
                'paused', j.status = 'inactive') ORDER BY j.created_at, j.id)
            FROM jobs j
            WHERE j.tenant_id = p.tenant_id AND j.created_by = p.user_id
              AND j.job_type = 'agent_cron'), '[]'::jsonb)),
    'configuration when history began', 'system'
FROM agent_profiles p
JOIN users u ON u.id = p.user_id AND u.tenant_id = p.tenant_id
WHERE p.deleted_at IS NULL;

-- Which built-in kind an agent was made from (add_builtin_agent), so the
-- console can show that built-in's switch beside it. Empty for an agent
-- an admin wrote.
ALTER TABLE agent_profiles ADD COLUMN builtin_kind TEXT NOT NULL DEFAULT '';

-- What a run led to, one row per thing that happened: how it ended, tool
-- calls that failed, what people did with the cards it filed, and what
-- happened to its task afterwards. Derived from the run, its transcript,
-- its cards and its task's log by a collector (agents.CollectSignals),
-- because the transcript and the job that links a run to its cards are
-- pruned after a week and these are kept as long as the run row.
-- A run about one person carries no detail text here, only the kind.
CREATE TABLE agent_signals (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    agent_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    run_id        UUID NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
    kind          TEXT NOT NULL,
    -- What it was derived from (a card id, a task event id); empty for a
    -- signal there is one of per run. Makes collecting idempotent.
    source        TEXT NOT NULL DEFAULT '',
    detail        TEXT NOT NULL DEFAULT '',
    quantity      INTEGER NOT NULL DEFAULT 1,
    occurred_at   TIMESTAMPTZ NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, run_id, kind, source)
);
CREATE INDEX agent_signals_agent ON agent_signals (tenant_id, agent_user_id, occurred_at DESC);

-- Set once a finished run's own signals (how it ended, failed tool calls)
-- have been collected, so the collector reads each transcript once.
ALTER TABLE agent_runs ADD COLUMN signals_at TIMESTAMPTZ;
CREATE INDEX agent_runs_signals_due ON agent_runs (tenant_id)
    WHERE signals_at IS NULL;
-- Finding the run a later event on a task belongs to (the collector), and
-- a task's run history (the console).
CREATE INDEX agent_runs_task ON agent_runs (tenant_id, task_id, created_at DESC)
    WHERE task_id IS NOT NULL;

-- When a person last edited an option on a pending decision card
-- (revise_decision_option): the only record that a draft was changed
-- before it was approved.
ALTER TABLE app_card_decisions ADD COLUMN revised_at TIMESTAMPTZ;

-- One review of one agent: what its runs led to over a window and the
-- changes proposed. A digest never changes an agent; a person opens a
-- proposal in the console and saves it, or does not.
CREATE TABLE agent_review_digests (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    agent_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    window_start  TIMESTAMPTZ NOT NULL,
    window_end    TIMESTAMPTZ NOT NULL,
    -- The counts the review was written from (agents.SignalReport).
    stats         JSONB NOT NULL DEFAULT '{}'::jsonb,
    observations  TEXT NOT NULL DEFAULT '',
    -- At most a few proposed changes (agents.Proposal).
    proposals     JSONB NOT NULL DEFAULT '[]'::jsonb,
    card_id       UUID REFERENCES app_cards(id) ON DELETE SET NULL,
    model         TEXT NOT NULL DEFAULT '',
    cost_usd      NUMERIC(12, 6) NOT NULL DEFAULT 0,
    key_source    TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX agent_review_digests_agent
    ON agent_review_digests (tenant_id, agent_user_id, created_at DESC);

-- +goose Down
DROP TABLE IF EXISTS agent_review_digests;
ALTER TABLE app_card_decisions DROP COLUMN IF EXISTS revised_at;
DROP INDEX IF EXISTS agent_runs_task;
DROP INDEX IF EXISTS agent_runs_signals_due;
ALTER TABLE agent_runs DROP COLUMN IF EXISTS signals_at;
DROP TABLE IF EXISTS agent_signals;
ALTER TABLE agent_profiles DROP COLUMN IF EXISTS builtin_kind;
DROP TABLE IF EXISTS agent_config_versions;
