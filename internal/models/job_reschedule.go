package models

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrJobNotReschedulable is returned when a job's schedule is not the
// caller's to set: Kit's own registered jobs, one-time jobs, and the rows
// behind an agent's runs and schedules, which have their own tools.
var ErrJobNotReschedulable = errors.New("this job's schedule cannot be changed here")

// RescheduleJob gives a recurring job a new cron expression and next run.
// A job that was parked (taken out of the schedule because its cron could
// not be parsed) comes back active with the reason cleared: this is the
// way back from ParkJob. A job that is running keeps running; its claim
// is not touched.
func RescheduleJob(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, cronExpr string, nextRun time.Time) error {
	tag, err := pool.Exec(ctx, `
		UPDATE jobs SET
			cron_expr = $3,
			next_run_at = $4,
			last_error = CASE WHEN status = $5 THEN NULL ELSE last_error END,
			status = CASE WHEN status = $5 THEN $6 ELSE status END
		WHERE tenant_id = $1 AND id = $2 AND run_once = false AND job_type = $7
	`, tenantID, jobID, cronExpr, nextRun, JobStatusInactive, JobStatusActive, JobTypeAgent)
	if err != nil {
		return fmt.Errorf("rescheduling job: %w", err)
	}
	if tag.RowsAffected() == 0 {
		j, err := GetJob(ctx, pool, tenantID, jobID)
		if err != nil {
			return err
		}
		if j == nil {
			return ErrJobNotFound
		}
		return ErrJobNotReschedulable
	}
	return nil
}
