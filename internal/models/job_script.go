package models

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// JobTypeScript is a scheduled library script: an approved script and
// its arguments, run in a sandbox with no model call. What it runs is in
// script_jobs, keyed by the job's id (internal/scripts).
const JobTypeScript JobType = "script"

// CreateScriptJobTx inserts a job of type script in the function lane,
// with its scope row, inside the caller's transaction. The caller links
// the script in the same transaction, so a script job never exists
// without one.
func CreateScriptJobTx(ctx context.Context, tx pgx.Tx, tenantID, createdBy uuid.UUID, description, cronExpr, tz, channelID string, runOnce bool, runAt *time.Time, roleID, userID *uuid.UUID) (*Job, error) {
	var nextRun time.Time
	if runOnce && runAt != nil {
		nextRun = runAt.UTC()
	} else {
		var err error
		if nextRun, err = NextCronRun(cronExpr, tz, time.Now()); err != nil {
			return nil, err
		}
	}
	row := tx.QueryRow(ctx, `
		INSERT INTO jobs (id, tenant_id, created_by, description, cron_expr, timezone, channel_id,
			run_once, next_run_at, job_type, lane, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING `+jobColumns,
		uuid.New(), tenantID, createdBy, description, cronExpr, tz, channelID,
		runOnce, nextRun, JobTypeScript, JobLaneFunction, JobStatusActive)
	job, err := scanJob(row)
	if err != nil {
		return nil, fmt.Errorf("creating script job: %w", err)
	}
	scopeID, err := GetOrCreateScopeTx(ctx, tx, tenantID, roleID, userID)
	if err != nil {
		return nil, fmt.Errorf("get-or-create scope: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO job_scopes (tenant_id, job_id, scope_id) VALUES ($1, $2, $3)`,
		tenantID, job.ID, scopeID); err != nil {
		return nil, fmt.Errorf("creating job scope: %w", err)
	}
	return &job, nil
}
