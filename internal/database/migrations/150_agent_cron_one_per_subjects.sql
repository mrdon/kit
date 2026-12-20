-- +goose Up

-- Two schedule_agent calls at once must not make two schedules over the
-- same group of people: the check in code reads before it writes.
CREATE UNIQUE INDEX IF NOT EXISTS jobs_agent_cron_subjects
    ON jobs (tenant_id, (config->>'subjects'))
    WHERE job_type = 'agent_cron' AND config->>'subjects' <> '';

-- +goose Down
DROP INDEX IF EXISTS jobs_agent_cron_subjects;
