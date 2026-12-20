-- +goose Up

-- Named, single-job agents that run Kit tasks (docs/agent-swarm.md).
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
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- The one Slack channel an agent may post in when its task was not
    -- asked for in a Slack thread. Set by an admin on the agent; empty
    -- means the agent says nothing in Slack outside the thread it was
    -- asked in.
    home_channel      TEXT NOT NULL DEFAULT '',
    -- Which built-in kind an agent was made from (add_builtin_agent), so
    -- the console can show that built-in's switch beside it. Empty for an
    -- agent an admin wrote.
    builtin_kind      TEXT NOT NULL DEFAULT ''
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
-- origin_slack_message_ts is the message the task was asked in, so an
-- agent's status reactions land on that message rather than on the top of
-- its thread: the two differ when the request was itself a reply.
ALTER TABLE app_tasks
    ADD COLUMN origin_slack_channel    TEXT,
    ADD COLUMN origin_slack_thread_ts  TEXT,
    ADD COLUMN on_behalf_of            UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN origin_slack_message_ts TEXT;

-- A reply in a thread is matched to the agent tasks asked for there on
-- every threaded Slack message, so the lookup has to be an index hit.
CREATE INDEX app_tasks_origin_thread
    ON app_tasks (tenant_id, origin_slack_channel, origin_slack_thread_ts)
    WHERE origin_slack_thread_ts IS NOT NULL;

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
    -- Which Anthropic key paid: 'global' until tenants bring their own.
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
    wake_requested_by  UUID REFERENCES users(id) ON DELETE SET NULL,
    -- A schedule is a jobs row of job_type 'agent_cron' owned by an agent
    -- (jobs.created_by). Each time it fires it queues one run per subject,
    -- or a single run when it names no subjects; schedule_job_id says
    -- which schedule a run came from, so a fire can tell that the last run
    -- for the same subject is still going and leave it alone.
    schedule_job_id    UUID REFERENCES jobs(id) ON DELETE SET NULL,
    -- Set once a finished run's own signals (how it ended, failed tool
    -- calls) have been collected, so the collector reads each transcript
    -- once.
    signals_at         TIMESTAMPTZ,
    -- Wall-clock time a run held a sandbox open, for visibility. It costs
    -- nothing extra in money: the runner is the tenant's own machine.
    sandbox_ms         BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX agent_runs_agent ON agent_runs (tenant_id, agent_user_id, created_at DESC);
CREATE INDEX agent_runs_job ON agent_runs (tenant_id, job_id);
CREATE INDEX agent_runs_schedule ON agent_runs (tenant_id, schedule_job_id, created_at DESC)
    WHERE schedule_job_id IS NOT NULL;
CREATE INDEX agent_runs_signals_due ON agent_runs (tenant_id)
    WHERE signals_at IS NULL;
-- Finding the run a later event on a task belongs to (the collector), and
-- a task's run history (the console).
CREATE INDEX agent_runs_task ON agent_runs (tenant_id, task_id, created_at DESC)
    WHERE task_id IS NOT NULL;
-- One live run per task: a second wake while one is queued, running or
-- waiting on a card is refused rather than run alongside it.
CREATE UNIQUE INDEX agent_runs_one_live_per_task
    ON agent_runs (tenant_id, task_id)
    WHERE task_id IS NOT NULL AND status IN ('queued', 'running', 'waiting_decision');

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
DROP TABLE IF EXISTS agent_signals;
DROP TABLE IF EXISTS agent_config_versions;
DROP TABLE IF EXISTS agent_runs;
DROP INDEX IF EXISTS app_tasks_origin_thread;
ALTER TABLE app_tasks
    DROP COLUMN IF EXISTS origin_slack_message_ts,
    DROP COLUMN IF EXISTS on_behalf_of,
    DROP COLUMN IF EXISTS origin_slack_thread_ts,
    DROP COLUMN IF EXISTS origin_slack_channel;
DROP TABLE IF EXISTS agent_tools;
DROP TABLE IF EXISTS agent_profiles;
DROP INDEX IF EXISTS users_agent_name_unique;
ALTER TABLE users DROP COLUMN IF EXISTS is_agent;
