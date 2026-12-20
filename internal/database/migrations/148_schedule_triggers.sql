-- +goose Up

-- One jobs row per binding of the "schedule" trigger kind (job_type
-- 'trigger_schedule'; config->>'binding_id' names the binding).
CREATE UNIQUE INDEX jobs_trigger_schedule_binding
    ON jobs (tenant_id, (config->>'binding_id'))
    WHERE job_type = 'trigger_schedule';

-- +goose Down
DROP INDEX IF EXISTS jobs_trigger_schedule_binding;
