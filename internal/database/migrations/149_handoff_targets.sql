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

-- +goose Down
DROP TABLE app_task_handoff_targets;
