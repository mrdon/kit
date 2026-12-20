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

// ReleaseAgentTaskJob marks a claimed agent_task job completed. claim is
// the token of the claim the stretch ran under; a stretch that lost its
// claim releases nothing. A nil claim releases the row whoever holds it,
// for the sweep that ends a run nobody is behind any more.
//
// A run that stops to wait for an approval leaves its job completed, and
// approving the card puts it back in the queue (RequeueJobForResumeTx).
// If the approval landed while the stretch was still running, the resume
// was recorded on the row instead and this write requeues it: the result
// then says Requeued and the caller should kick the scheduler.
func ReleaseAgentTaskJob(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, claim *uuid.UUID, lastError *string) (JobRelease, error) {
	if claim == nil {
		var requeued bool
		err := pool.QueryRow(ctx, `
			WITH before AS (
				SELECT id, requeue_pending FROM jobs
				WHERE tenant_id = $1 AND id = $2 AND status = 'running' FOR UPDATE
			)
			UPDATE jobs j SET `+releaseSets(JobStatusCompleted, "j.next_run_at")+`, last_error = $3
			FROM before b WHERE j.id = b.id AND j.tenant_id = $1
			RETURNING b.requeue_pending`, tenantID, jobID, lastError).Scan(&requeued)
		if errors.Is(err, pgx.ErrNoRows) {
			return JobRelease{}, nil
		}
		if err != nil {
			return JobRelease{}, fmt.Errorf("releasing agent run job: %w", err)
		}
		return JobRelease{Applied: true, Requeued: requeued}, nil
	}
	return finishJob(ctx, pool, "releasing agent run job",
		releaseSets(JobStatusCompleted, "j.next_run_at")+`, last_error = $4`,
		tenantID, jobID, claim, lastError)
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
