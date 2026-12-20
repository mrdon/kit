package models

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// JobTypeAgentCron is a named agent's schedule (the agents app owns the
// runner). Firing it calls no model: it queues agent_task rows, one per
// run, so it sits in the function lane and the runs it queues are what
// the agent lane's per-tenant cap applies to.
const JobTypeAgentCron JobType = "agent_cron"

// ErrJobBusy is returned when a job can't be changed because a scheduler
// is running it right now.
var ErrJobBusy = errors.New("the schedule is firing right now; try again in a moment")

// ErrJobNotFound is returned when a job a write names does not exist.
var ErrJobNotFound = errors.New("job not found")

// CreateAgentCronJobTx writes an agent's schedule: recurring, created by
// the agent's own users row, first due at the next cron fire. Like an
// agent_task row it has no job_scopes row: only admins manage agents, and
// admins list jobs without the scope join.
func CreateAgentCronJobTx(ctx context.Context, tx pgx.Tx, tenantID, agentUserID uuid.UUID, description, cronExpr, tz string, config []byte) (*Job, error) {
	next, err := NextCronRun(cronExpr, tz, time.Now())
	if err != nil {
		return nil, err
	}
	row := tx.QueryRow(ctx, `
		INSERT INTO jobs (id, tenant_id, created_by, description, cron_expr, timezone,
			channel_id, run_once, job_type, lane, status, next_run_at, config)
		VALUES ($1, $2, $3, $4, $5, $6, '', false, $7, $8, $9, $10, $11)
		RETURNING `+jobColumns,
		uuid.New(), tenantID, agentUserID, description, cronExpr, tz,
		JobTypeAgentCron, JobLaneFunction, JobStatusActive, next, config)
	job, err := scanJob(row)
	if err != nil {
		return nil, fmt.Errorf("creating agent schedule: %w", err)
	}
	return &job, nil
}

// ListAgentCronJobs returns a tenant's agent schedules, oldest first,
// optionally for one agent.
func ListAgentCronJobs(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, agentUserID *uuid.UUID) ([]Job, error) {
	rows, err := pool.Query(ctx, `
		SELECT `+jobColumns+` FROM jobs
		WHERE tenant_id = $1 AND job_type = $2 AND ($3::uuid IS NULL OR created_by = $3)
		ORDER BY created_at, id`, tenantID, JobTypeAgentCron, agentUserID)
	if err != nil {
		return nil, fmt.Errorf("listing agent schedules: %w", err)
	}
	return collectJobs(rows)
}

// SetAgentCronJobPaused pauses or resumes an agent schedule. A resumed
// schedule is due at its next fire from now: fires missed while it was
// paused are not made up. Pausing waits for a fire in progress (ErrJobBusy).
func SetAgentCronJobPaused(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, paused bool, nextRun time.Time) error {
	from, to := JobStatusInactive, JobStatusActive
	if paused {
		from, to = JobStatusActive, JobStatusInactive
	}
	var status JobStatus
	err := pool.QueryRow(ctx, `
		WITH before AS (
			SELECT id, status FROM jobs
			WHERE tenant_id = $1 AND id = $2 AND job_type = $3 FOR UPDATE
		), changed AS (
			UPDATE jobs j SET status = $5,
				next_run_at = CASE WHEN $6 THEN j.next_run_at ELSE $7::timestamptz END
			FROM before b WHERE j.tenant_id = $1 AND j.id = b.id AND b.status = $4
		)
		SELECT status FROM before`,
		tenantID, jobID, JobTypeAgentCron, from, to, paused, nextRun).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrJobNotFound
	}
	if err != nil {
		return fmt.Errorf("pausing agent schedule: %w", err)
	}
	if status == JobStatusRunning {
		return ErrJobBusy
	}
	return nil
}

// UpdateAgentCronJob replaces an agent schedule's cron expression, label
// and config. The next fire is recomputed by the caller.
func UpdateAgentCronJob(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, description, cronExpr string, config []byte, nextRun time.Time) error {
	tag, err := pool.Exec(ctx, `
		UPDATE jobs SET description = $4, cron_expr = $5, config = $6,
			next_run_at = CASE WHEN status = 'running' THEN next_run_at ELSE $7::timestamptz END
		WHERE tenant_id = $1 AND id = $2 AND job_type = $3`,
		tenantID, jobID, JobTypeAgentCron, description, cronExpr, config, nextRun)
	if err != nil {
		return fmt.Errorf("updating agent schedule: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrJobNotFound
	}
	return nil
}

// DeleteAgentCronJobs removes an agent's schedules: all of them, or one.
func DeleteAgentCronJobs(ctx context.Context, pool *pgxpool.Pool, tenantID, agentUserID uuid.UUID, jobID *uuid.UUID) (int64, error) {
	tag, err := pool.Exec(ctx, `
		DELETE FROM jobs
		WHERE tenant_id = $1 AND created_by = $2 AND job_type = $3
		  AND ($4::uuid IS NULL OR id = $4)`, tenantID, agentUserID, JobTypeAgentCron, jobID)
	if err != nil {
		return 0, fmt.Errorf("deleting agent schedules: %w", err)
	}
	return tag.RowsAffected(), nil
}

// PostponeJobTx moves a just-queued job's due time d into the future.
func PostponeJobTx(ctx context.Context, tx pgx.Tx, tenantID, jobID uuid.UUID, d time.Duration) error {
	_, err := tx.Exec(ctx, `
		UPDATE jobs SET next_run_at = now() + make_interval(secs => $3)
		WHERE tenant_id = $1 AND id = $2`, tenantID, jobID, d.Seconds())
	if err != nil {
		return fmt.Errorf("postponing job: %w", err)
	}
	return nil
}
