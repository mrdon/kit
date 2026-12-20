-- +goose Up
-- Who last gave a task to its agent (created it with the agent as assignee,
-- or assigned it later). A tool that shows admin-only data runs for an agent
-- only while this person is an admin, checked at call time.
CREATE TABLE agent_task_requesters (
    tenant_id UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    task_id   UUID NOT NULL,
    user_id   UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    set_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, task_id)
);

-- +goose Down
DROP TABLE agent_task_requesters;
