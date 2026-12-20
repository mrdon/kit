-- +goose Up

-- Agents in Slack (docs/agent-swarm.md, P2).
--
-- The message a task was asked in, so an agent's status reactions land on
-- that message rather than on the top of its thread: the two differ when
-- the request was itself a reply.
ALTER TABLE app_tasks ADD COLUMN origin_slack_message_ts TEXT;

-- A reply in a thread is matched to the agent tasks asked for there on
-- every threaded Slack message, so the lookup has to be an index hit.
CREATE INDEX app_tasks_origin_thread
    ON app_tasks (tenant_id, origin_slack_channel, origin_slack_thread_ts)
    WHERE origin_slack_thread_ts IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS app_tasks_origin_thread;
ALTER TABLE app_tasks DROP COLUMN IF EXISTS origin_slack_message_ts;
