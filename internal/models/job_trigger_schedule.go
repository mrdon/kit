package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// JobTypeTriggerSchedule is the jobs row behind a binding of the
// "schedule" trigger kind (the agents app owns the runner). Firing it
// calls no model: it opens a task for the binding's agent, so it sits in
// the function lane. config holds {"binding_id": ...}; the cron, the task
// template and the rest live on the binding.
const JobTypeTriggerSchedule JobType = "trigger_schedule"

// TriggerScheduleConfig is the config of a trigger_schedule job.
type TriggerScheduleConfig struct {
	BindingID uuid.UUID `json:"binding_id"`
	// ResumeAt is the scheduled instant a firing failed or was refused
	// at: the next run starts from it, so the period is not lost.
	ResumeAt *time.Time `json:"resume_at,omitempty"`
}

// TriggerScheduleConfigOf reads a trigger_schedule job's config.
func (j Job) TriggerScheduleConfigOf() (TriggerScheduleConfig, error) {
	var cfg TriggerScheduleConfig
	if err := json.Unmarshal(j.Config, &cfg); err != nil || cfg.BindingID == uuid.Nil {
		return cfg, errors.New("the job does not name its binding")
	}
	return cfg, nil
}

// SetTriggerScheduleResume records (or, with nil, clears) the instant a
// schedule job resumes from.
func SetTriggerScheduleResume(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, tenantID, jobID uuid.UUID, at *time.Time) error {
	var text *string
	if at != nil {
		s := at.UTC().Format(time.RFC3339Nano)
		text = &s
	}
	_, err := q.Exec(ctx, `
		UPDATE jobs SET config = CASE WHEN $3::text IS NULL THEN config - 'resume_at'
			ELSE jsonb_set(config, '{resume_at}', to_jsonb($3::text)) END
		WHERE tenant_id = $1 AND id = $2 AND job_type = $4`, tenantID, jobID, text, JobTypeTriggerSchedule)
	if err != nil {
		return fmt.Errorf("recording where a schedule resumes: %w", err)
	}
	return nil
}

// TriggerScheduleBinding reads the binding a trigger_schedule job fires.
func (j Job) TriggerScheduleBinding() (uuid.UUID, error) {
	var cfg TriggerScheduleConfig
	if err := json.Unmarshal(j.Config, &cfg); err != nil || cfg.BindingID == uuid.Nil {
		return uuid.Nil, errors.New("the job does not name its binding")
	}
	return cfg.BindingID, nil
}

// UpsertTriggerScheduleJobTx makes or updates the job behind a binding
// inside the caller's transaction. A job that is switched on is due at the
// next fire from now when it is new, was off, or its cron or timezone
// changed; one that stays on with the same schedule keeps its due time, so
// an edit to the template does not push a fire that is already waiting.
// One that is switched off is inactive: it is kept, with its history.
func UpsertTriggerScheduleJobTx(ctx context.Context, tx pgx.Tx, tenantID, createdBy, bindingID uuid.UUID, description, cronExpr, tz string, enabled bool) error {
	next, err := NextCronRun(cronExpr, tz, time.Now())
	if err != nil {
		return err
	}
	cfg, err := json.Marshal(TriggerScheduleConfig{BindingID: bindingID})
	if err != nil {
		return fmt.Errorf("encoding schedule config: %w", err)
	}
	status := JobStatusInactive
	if enabled {
		status = JobStatusActive
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO jobs (id, tenant_id, created_by, description, cron_expr, timezone,
			channel_id, run_once, job_type, lane, status, next_run_at, config)
		VALUES ($1, $2, $3, $4, $5, $6, '', false, $7, $8, $9, $10, $11)
		ON CONFLICT (tenant_id, (config->>'binding_id')) WHERE job_type = 'trigger_schedule'
		DO UPDATE SET
			next_run_at = CASE
				WHEN jobs.status = 'running' THEN jobs.next_run_at
				WHEN jobs.status = 'active' AND $9 = 'active'
					AND jobs.cron_expr = EXCLUDED.cron_expr AND jobs.timezone = EXCLUDED.timezone THEN jobs.next_run_at
				ELSE EXCLUDED.next_run_at END,
			status = CASE WHEN jobs.status = 'running' THEN jobs.status ELSE EXCLUDED.status END,
			description = EXCLUDED.description, cron_expr = EXCLUDED.cron_expr,
			timezone = EXCLUDED.timezone, last_error = NULL`,
		uuid.New(), tenantID, createdBy, description, cronExpr, tz,
		JobTypeTriggerSchedule, JobLaneFunction, string(status), next, cfg)
	if err != nil {
		return fmt.Errorf("saving schedule job: %w", err)
	}
	return nil
}

// DeleteTriggerScheduleJobTx removes the job behind a binding.
func DeleteTriggerScheduleJobTx(ctx context.Context, tx pgx.Tx, tenantID, bindingID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM jobs WHERE tenant_id = $1 AND job_type = $2 AND config->>'binding_id' = $3`,
		tenantID, JobTypeTriggerSchedule, bindingID.String())
	if err != nil {
		return fmt.Errorf("deleting schedule job: %w", err)
	}
	return nil
}

// GetTriggerScheduleJob finds the job behind a binding, or nil.
func GetTriggerScheduleJob(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, tenantID, bindingID uuid.UUID) (*Job, error) {
	j, err := scanJob(q.QueryRow(ctx, `
		SELECT `+jobColumns+` FROM jobs
		WHERE tenant_id = $1 AND job_type = $2 AND config->>'binding_id' = $3`,
		tenantID, JobTypeTriggerSchedule, bindingID.String()))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // none is not an error
	}
	if err != nil {
		return nil, fmt.Errorf("loading schedule job: %w", err)
	}
	return &j, nil
}
