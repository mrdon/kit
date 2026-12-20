-- +goose Up
-- What a person has let a named agent do with their own data (their mailbox
-- today). Granted and revoked by that person only. A delegation is inert
-- while its agent is switched off or deleted.
CREATE TABLE agent_delegations (
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    agent_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    permission    TEXT NOT NULL,
    granted_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, user_id, agent_user_id, permission)
);
CREATE INDEX agent_delegations_agent ON agent_delegations (tenant_id, agent_user_id);

-- A card only the people it is scoped to can open or answer: unlike an
-- ordinary card, an admin outside its scopes cannot see it either. A send an
-- agent files while acting as a person is one.
ALTER TABLE app_cards ADD COLUMN private BOOLEAN NOT NULL DEFAULT false;

-- The message a routed task is a reply to, read off the batch by code (never
-- written by the model): send_email on the task threads under it. The sender
-- and subject are other people's words and are quoted wherever shown.
ALTER TABLE app_tasks
    ADD COLUMN reply_message_id TEXT,
    ADD COLUMN reply_from TEXT,
    ADD COLUMN reply_subject TEXT;

-- +goose Down
ALTER TABLE app_cards DROP COLUMN private;
ALTER TABLE app_tasks DROP COLUMN reply_subject, DROP COLUMN reply_from, DROP COLUMN reply_message_id;
DROP TABLE agent_delegations;
