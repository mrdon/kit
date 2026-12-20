-- +goose Up
-- Which agents a person's mail may be routed to: set by that person only,
-- read by the route_task tool in a run about them.
CREATE TABLE app_task_handoff_targets (
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    agent_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, user_id, agent_user_id)
);

-- A task built from an email: text a stranger wrote reached its fields.
-- Unlike untrusted_input (which refuses an agent holding an external
-- tool), a run on such a task may hold one, but every gate card it raises
-- carries a banner naming whose mail it came from.
ALTER TABLE app_tasks
    ADD COLUMN from_mail BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN from_mail_user_id UUID REFERENCES users(id) ON DELETE SET NULL;

-- +goose Down
ALTER TABLE app_tasks DROP COLUMN from_mail_user_id, DROP COLUMN from_mail;
DROP TABLE app_task_handoff_targets;
