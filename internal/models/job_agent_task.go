package models

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CreateAgentTaskJobTx queues the jobs row that carries one run of a named
// agent (job_type 'agent_task'): run once, due now, in the agent lane, and
// created by the agent's own users row.
//
// It writes no job_scopes row. That, plus the job_type filter in
// ListAllJobs and ListJobsForContext, keeps run rows out of every job
// listing: they are plumbing, and agent_runs is where a run is read.
func CreateAgentTaskJobTx(ctx context.Context, tx pgx.Tx, tenantID, agentUserID uuid.UUID, description, tz, channelID string, config []byte) (*Job, error) {
	row := tx.QueryRow(ctx, `
		INSERT INTO jobs (id, tenant_id, created_by, description, cron_expr, timezone,
			channel_id, run_once, job_type, lane, status, next_run_at, config)
		VALUES ($1, $2, $3, $4, '', $5, $6, true, $7, $8, $9, now(), $10)
		RETURNING `+jobColumns,
		uuid.New(), tenantID, agentUserID, description, tz, channelID,
		JobTypeAgentTask, JobLaneAgent, JobStatusActive, config)
	job, err := scanJob(row)
	if err != nil {
		return nil, fmt.Errorf("creating agent run job: %w", err)
	}
	return &job, nil
}

// ReleaseAgentTaskJob marks a claimed agent_task job completed, unless it
// was requeued while it ran. A run that stops to wait for an approval
// leaves its job completed; approving the card flips the job back to
// active (RequeueJobForResumeTx). If the approval lands before the runner
// gets here, the job is already active again and must stay that way, so
// this only touches a row that is still 'running'.
func ReleaseAgentTaskJob(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, lastError *string) error {
	_, err := pool.Exec(ctx, `
		UPDATE jobs SET last_run_at = now(), status = $3, last_error = $4, claimed_at = NULL
		WHERE tenant_id = $1 AND id = $2 AND status = $5
	`, tenantID, jobID, JobStatusCompleted, lastError, JobStatusRunning)
	if err != nil {
		return fmt.Errorf("releasing agent run job: %w", err)
	}
	return nil
}

// PruneAgentTaskJobs deletes a tenant's finished agent_task jobs older than
// the cutoff, except the ones in keep (jobs whose run is still waiting on
// an approval card and will be requeued when it is answered).
func PruneAgentTaskJobs(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, olderThan time.Time, keep []uuid.UUID) (int64, error) {
	tag, err := pool.Exec(ctx, `
		DELETE FROM jobs
		WHERE tenant_id = $1 AND job_type = $2 AND status = $3
		  AND COALESCE(last_run_at, created_at) < $4
		  AND NOT (id = ANY($5))
	`, tenantID, JobTypeAgentTask, JobStatusCompleted, olderThan, keep)
	if err != nil {
		return 0, fmt.Errorf("pruning agent run jobs: %w", err)
	}
	return tag.RowsAffected(), nil
}

// SetAgentTaskJobConfig replaces the config of an agent_task job. The
// agents app uses it to rewrite a live run's tool policy when the agent's
// grants change, so a revoked tool stops working for runs already queued
// or waiting, not only for the next one.
func SetAgentTaskJobConfig(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, config []byte) error {
	_, err := pool.Exec(ctx, `
		UPDATE jobs SET config = $3
		WHERE tenant_id = $1 AND id = $2 AND job_type = $4
	`, tenantID, jobID, config, JobTypeAgentTask)
	if err != nil {
		return fmt.Errorf("updating agent run job config: %w", err)
	}
	return nil
}
