package scripts

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Triggers: what started a run.
const (
	TriggerPerson   = "person"
	TriggerAgentRun = "agent_run"
	TriggerJob      = "job"
	TriggerSample   = "sample"
)

// ErrTooManyRuns is returned when the tenant already has as many script
// runs in flight as it may.
var ErrTooManyRuns = errors.New("too many scripts are running for this workspace right now; try again shortly")

// ErrScheduledBusy is returned to a scheduled run when the tenant already
// has as many scheduled script runs in flight as it may. The job waits;
// it has not failed.
var ErrScheduledBusy = errors.New("this workspace's scheduled scripts are busy; the job will run shortly")

// RunStart is what is known about a run before it executes.
type RunStart struct {
	TenantID   uuid.UUID
	ScriptID   *uuid.UUID
	Builtin    string
	ScriptName string
	VersionID  *uuid.UUID
	SHA256     string
	Trigger    string
	RunBy      uuid.UUID
	AgentRunID *uuid.UUID
	JobID      *uuid.UUID
	// Args is the arguments as JSON, or empty when they are withheld.
	Args string
}

// RunEnd is how a run finished.
type RunEnd struct {
	OK       bool
	ExitCode *int
	Duration time.Duration
	Summary  string
	Error    string
}

// Run is one row of script_runs.
type Run struct {
	ID         uuid.UUID
	ScriptID   *uuid.UUID
	Builtin    string
	ScriptName string
	Trigger    string
	RunBy      *uuid.UUID
	JobID      *uuid.UUID
	Args       string
	Status     string
	ExitCode   *int
	DurationMS int64
	Summary    string
	Error      string
	StartedAt  time.Time
}

// StartRun records a run as running, unless the tenant is at its cap of
// runs in flight. The count and the insert happen under one per-tenant
// lock, so the cap holds across Kit processes.
func (s *Store) StartRun(ctx context.Context, r RunStart) (uuid.UUID, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("beginning: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('script_runs:' || $1::text, 0))`, r.TenantID); err != nil {
		return uuid.Nil, fmt.Errorf("locking script runs: %w", err)
	}
	var running int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM script_runs
		WHERE tenant_id = $1 AND status = 'running' AND started_at > now() - $2::interval`,
		r.TenantID, StaleRun.String()).Scan(&running); err != nil {
		return uuid.Nil, fmt.Errorf("counting script runs: %w", err)
	}
	if r.Trigger == TriggerJob {
		var scheduled int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM script_runs
			WHERE tenant_id = $1 AND status = 'running' AND trigger = 'job' AND started_at > now() - $2::interval`,
			r.TenantID, StaleRun.String()).Scan(&scheduled); err != nil {
			return uuid.Nil, fmt.Errorf("counting scheduled script runs: %w", err)
		}
		if scheduled >= MaxScheduledRuns {
			return uuid.Nil, ErrScheduledBusy
		}
	}
	if running >= MaxConcurrentRuns {
		return uuid.Nil, ErrTooManyRuns
	}
	var id uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO script_runs (tenant_id, script_id, builtin, script_name, version_id, sha256,
			trigger, run_by, agent_run_id, job_id, args)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id`,
		r.TenantID, r.ScriptID, r.Builtin, r.ScriptName, r.VersionID, r.SHA256,
		r.Trigger, r.RunBy, r.AgentRunID, r.JobID, Clip(r.Args, MaxSummaryBytes)).Scan(&id)
	if err != nil {
		return uuid.Nil, fmt.Errorf("recording script run: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, fmt.Errorf("recording script run: %w", err)
	}
	return id, nil
}

// FinishRun records how a run ended.
func (s *Store) FinishRun(ctx context.Context, tenantID, runID uuid.UUID, e RunEnd) error {
	status := "failed"
	if e.OK {
		status = "ok"
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE script_runs SET status = $3, exit_code = $4, duration_ms = $5, output_summary = $6,
			error = $7, finished_at = now()
		WHERE tenant_id = $1 AND id = $2`,
		tenantID, runID, status, e.ExitCode, e.Duration.Milliseconds(),
		Clip(e.Summary, MaxSummaryBytes), Clip(e.Error, MaxSummaryBytes))
	if err != nil {
		return fmt.Errorf("finishing script run: %w", err)
	}
	return nil
}

// Runs returns the latest runs of one script (or one built-in), newest
// first.
func (s *Store) Runs(ctx context.Context, tenantID uuid.UUID, scriptID *uuid.UUID, builtin string, limit int) ([]Run, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, script_id, builtin, script_name, trigger, run_by, job_id, args, status, exit_code,
			duration_ms, output_summary, error, started_at
		FROM script_runs
		WHERE tenant_id = $1 AND (($2::uuid IS NOT NULL AND script_id = $2) OR ($2::uuid IS NULL AND script_id IS NULL AND builtin = $3))
		ORDER BY started_at DESC LIMIT $4`, tenantID, scriptID, builtin, limit)
	if err != nil {
		return nil, fmt.Errorf("listing script runs: %w", err)
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		if err := rows.Scan(&r.ID, &r.ScriptID, &r.Builtin, &r.ScriptName, &r.Trigger, &r.RunBy, &r.JobID, &r.Args,
			&r.Status, &r.ExitCode, &r.DurationMS, &r.Summary, &r.Error, &r.StartedAt); err != nil {
			return nil, fmt.Errorf("reading script run: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneRuns deletes a tenant's finished runs older than RunRetention and
// closes rows left "running" by a Kit process that died.
func (s *Store) PruneRuns(ctx context.Context, tenantID uuid.UUID, now time.Time) (int64, error) {
	if _, err := s.pool.Exec(ctx, `
		UPDATE script_runs SET status = 'failed', error = 'abandoned: Kit stopped while it ran', finished_at = now()
		WHERE tenant_id = $1 AND status = 'running' AND started_at < $2`,
		tenantID, now.Add(-StaleRun)); err != nil {
		return 0, fmt.Errorf("closing abandoned script runs: %w", err)
	}
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM script_runs WHERE tenant_id = $1 AND status <> 'running' AND started_at < $2`,
		tenantID, now.Add(-RunRetention))
	if err != nil {
		return 0, fmt.Errorf("pruning script runs: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Job is one row of script_jobs: what a scheduled job runs and where its
// output goes.
type Job struct {
	JobID    uuid.UUID
	ScriptID *uuid.UUID
	Builtin  string
	Args     string
	Output   string
	Failures int
	// ResolveToken is the resolve token of the card that created the job.
	ResolveToken *uuid.UUID
}

// LinkJobTx records what a new jobs row runs, in the transaction that
// creates the row.
func LinkJobTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, j Job) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO script_jobs (tenant_id, job_id, script_id, builtin, args, output, resolve_token)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, tenantID, j.JobID, j.ScriptID, j.Builtin, j.Args, j.Output, j.ResolveToken)
	if err != nil {
		return fmt.Errorf("linking job to script: %w", err)
	}
	return nil
}

// JobByToken finds the job a confirmation card already created, by the
// card's resolve token, or ErrNotFound.
func (s *Store) JobByToken(ctx context.Context, tenantID, resolveToken uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT job_id FROM script_jobs WHERE tenant_id = $1 AND resolve_token = $2`, tenantID, resolveToken).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrNotFound
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("finding job by card: %w", err)
	}
	return id, nil
}

// GetJob returns what a scheduled job runs, or ErrNotFound.
func (s *Store) GetJob(ctx context.Context, tenantID, jobID uuid.UUID) (*Job, error) {
	j := Job{JobID: jobID}
	err := s.pool.QueryRow(ctx, `
		SELECT script_id, builtin, args, output, consecutive_failures FROM script_jobs
		WHERE tenant_id = $1 AND job_id = $2`, tenantID, jobID).
		Scan(&j.ScriptID, &j.Builtin, &j.Args, &j.Output, &j.Failures)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading script job: %w", err)
	}
	return &j, nil
}

// UpdateJob replaces a scheduled job's arguments and output routing;
// an empty string leaves that one as it is.
func (s *Store) UpdateJob(ctx context.Context, tenantID, jobID uuid.UUID, args, output string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE script_jobs SET args = CASE WHEN $3 = '' THEN args ELSE $3 END,
			output = CASE WHEN $4 = '' THEN output ELSE $4 END, updated_at = now()
		WHERE tenant_id = $1 AND job_id = $2`, tenantID, jobID, args, output)
	if err != nil {
		return fmt.Errorf("updating script job: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordJobOutcome updates a scheduled job's run of consecutive failures
// and returns the count before and after. The update is one statement,
// so two runs finishing at once never both see the same count.
func (s *Store) RecordJobOutcome(ctx context.Context, tenantID, jobID uuid.UUID, failed bool) (before, after int, err error) {
	err = s.pool.QueryRow(ctx, `
		UPDATE script_jobs j SET consecutive_failures = CASE WHEN $3 THEN j.consecutive_failures + 1 ELSE 0 END,
			updated_at = now()
		FROM (SELECT consecutive_failures FROM script_jobs WHERE tenant_id = $1 AND job_id = $2 FOR UPDATE) old
		WHERE j.tenant_id = $1 AND j.job_id = $2
		RETURNING old.consecutive_failures, j.consecutive_failures`, tenantID, jobID, failed).Scan(&before, &after)
	if err != nil {
		return 0, 0, fmt.Errorf("recording script job outcome: %w", err)
	}
	return before, after, nil
}

// claimFence is the scheduler's rule for a write made after a claimed
// run (models' claimFence, restated here because this package cannot
// import it): with a claim token the write lands only while the row is
// still running under that claim, so a run whose claim was recovered and
// taken by another scheduler cannot move the row the new claim owns;
// without one (a job run by hand) it lands unless a claim is in flight.
// $1 is the tenant, $2 the job, $3 the claim token.
const claimFence = ` tenant_id = $1 AND id = $2 AND (
		($3::uuid IS NOT NULL AND status = 'running' AND claim_token = $3)
		OR ($3::uuid IS NULL AND NOT (status = 'running' AND claim_token IS NOT NULL)))`

// PauseJob marks a scheduled job inactive, for a script that was retired
// while the job ran. claim is the claim the run was made under.
func (s *Store) PauseJob(ctx context.Context, tenantID, jobID uuid.UUID, claim *uuid.UUID, lastError string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE jobs SET status = 'inactive', last_run_at = now(), last_error = $4,
			claimed_at = NULL, claim_token = NULL
		WHERE`+claimFence, tenantID, jobID, claim, lastError)
	if err != nil {
		return fmt.Errorf("pausing script job: %w", err)
	}
	return nil
}

// DeferJob puts a claimed job back on the queue to run again shortly,
// giving up its claim (and with it the slot it held in the scheduler's
// lane). It is not a run: last_run_at, last_error and the failure count
// are left as they were. claim is the claim the run was made under.
func (s *Store) DeferJob(ctx context.Context, tenantID, jobID uuid.UUID, claim *uuid.UUID, delay time.Duration) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE jobs SET status = 'active', claimed_at = NULL, claim_token = NULL,
			next_run_at = now() + $4::interval
		WHERE status IN ('active', 'running') AND`+claimFence, tenantID, jobID, claim, delay.String())
	if err != nil {
		return fmt.Errorf("deferring script job: %w", err)
	}
	return nil
}
