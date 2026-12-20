-- +goose Up

-- A schedule is a jobs row of job_type 'agent_cron' owned by an agent
-- (jobs.created_by). Each time it fires it queues one run per subject,
-- or a single run when it names no subjects; schedule_job_id says which
-- schedule a run came from, so a fire can tell that the last run for the
-- same subject is still going and leave it alone.
ALTER TABLE agent_runs
    ADD COLUMN schedule_job_id UUID REFERENCES jobs(id) ON DELETE SET NULL;
CREATE INDEX agent_runs_schedule ON agent_runs (tenant_id, schedule_job_id, created_at DESC)
    WHERE schedule_job_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS agent_runs_schedule;
ALTER TABLE agent_runs DROP COLUMN IF EXISTS schedule_job_id;
