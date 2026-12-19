-- +goose Up

-- The one Slack channel an agent may post in when its task was not asked
-- for in a Slack thread. Set by an admin on the agent; empty means the
-- agent says nothing in Slack outside the thread it was asked in.
ALTER TABLE agent_profiles ADD COLUMN home_channel TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE agent_profiles DROP COLUMN IF EXISTS home_channel;
