package agents

// Rows and queries for agent_runs, the audit index of every run. The
// transcript is in session_events under the run's session.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/anthropic"
)

// Run statuses. A run is live while queued, running or waiting on a card.
const (
	StatusQueued          = "queued"
	StatusRunning         = "running"
	StatusWaitingDecision = "waiting_decision"
	StatusCompleted       = "completed"
	StatusStoppedLimit    = "stopped_limit"
	StatusFailed          = "failed"
	StatusSkippedBudget   = "skipped_budget"
	StatusSkippedRuns     = "skipped_runs"
)

// Run triggers: what woke the agent.
const (
	TriggerTask    = "task"
	TriggerComment = "comment"
	TriggerCron    = "cron"
	TriggerCode    = "code"
)

// Run is one agent_runs row.
type Run struct {
	ID               uuid.UUID
	TenantID         uuid.UUID
	AgentUserID      uuid.UUID
	TaskID           *uuid.UUID
	JobID            *uuid.UUID
	SessionID        *uuid.UUID
	Trigger          string
	RequestedBy      *uuid.UUID
	OnBehalfOf       *uuid.UUID
	Model            string
	Status           string
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CostUSD          float64
	KeySource        string
	KeySuffix        string
	Summary          string
	Error            string
	CreatedAt        time.Time
	StartedAt        *time.Time
	WaitingSince     *time.Time
	FinishedAt       *time.Time
	// WakeRequestedAt is set when a wake arrived while this run was live.
	WakeRequestedAt *time.Time
	WakeRequestedBy *uuid.UUID
	// ScheduleJobID is the schedule a cron run came from.
	ScheduleJobID *uuid.UUID
}

// IsLive reports whether the run still holds its task's one live slot.
func (r *Run) IsLive() bool {
	return r.Status == StatusQueued || r.Status == StatusRunning || r.Status == StatusWaitingDecision
}

// liveStatuses are the statuses IsLive is true for, for queries.
var liveStatuses = []string{StatusQueued, StatusRunning, StatusWaitingDecision}

const runColumns = `id, tenant_id, agent_user_id, task_id, job_id, session_id, trigger,
	requested_by, on_behalf_of, model, status, input_tokens, output_tokens,
	cache_read_tokens, cache_write_tokens, cost_usd::float8, key_source, key_suffix,
	summary, error, created_at, started_at, waiting_since, finished_at,
	wake_requested_at, wake_requested_by, schedule_job_id`

func scanRun(row pgx.Row) (*Run, error) {
	r := &Run{}
	err := row.Scan(&r.ID, &r.TenantID, &r.AgentUserID, &r.TaskID, &r.JobID, &r.SessionID,
		&r.Trigger, &r.RequestedBy, &r.OnBehalfOf, &r.Model, &r.Status, &r.InputTokens,
		&r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.CostUSD, &r.KeySource,
		&r.KeySuffix, &r.Summary, &r.Error, &r.CreatedAt, &r.StartedAt, &r.WaitingSince,
		&r.FinishedAt, &r.WakeRequestedAt, &r.WakeRequestedBy, &r.ScheduleJobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // not found is not an error
	}
	if err != nil {
		return nil, fmt.Errorf("scanning agent run: %w", err)
	}
	return r, nil
}

func getRun(ctx context.Context, q querier, tenantID, runID uuid.UUID) (*Run, error) {
	return scanRun(q.QueryRow(ctx,
		`SELECT `+runColumns+` FROM agent_runs WHERE tenant_id = $1 AND id = $2`, tenantID, runID))
}

// getRunByJob finds the run a jobs row carries.
func getRunByJob(ctx context.Context, q querier, tenantID, jobID uuid.UUID) (*Run, error) {
	return scanRun(q.QueryRow(ctx,
		`SELECT `+runColumns+` FROM agent_runs WHERE tenant_id = $1 AND job_id = $2
		 ORDER BY created_at DESC LIMIT 1`, tenantID, jobID))
}

// listRuns returns recent runs, newest first, optionally for one agent.
func listRuns(ctx context.Context, q querier, tenantID uuid.UUID, agentID *uuid.UUID, limit int) ([]Run, error) {
	rows, err := q.Query(ctx,
		`SELECT `+runColumns+` FROM agent_runs
		 WHERE tenant_id = $1 AND ($2::uuid IS NULL OR agent_user_id = $2)
		 ORDER BY created_at DESC LIMIT $3`, tenantID, agentID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing agent runs: %w", err)
	}
	return collectRuns(rows)
}

// liveRunsForTask returns the live runs on a task (at most one, by index).
func liveRunsForTask(ctx context.Context, q querier, tenantID, taskID uuid.UUID) ([]Run, error) {
	rows, err := q.Query(ctx,
		`SELECT `+runColumns+` FROM agent_runs
		 WHERE tenant_id = $1 AND task_id = $2
		   AND status IN ('queued', 'running', 'waiting_decision')`, tenantID, taskID)
	if err != nil {
		return nil, fmt.Errorf("listing live runs: %w", err)
	}
	return collectRuns(rows)
}

func collectRuns(rows pgx.Rows) ([]Run, error) {
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// insertRun writes a new run row.
func insertRun(ctx context.Context, q querier, r *Run) error {
	_, err := q.Exec(ctx, `
		INSERT INTO agent_runs (id, tenant_id, agent_user_id, task_id, job_id, trigger,
			requested_by, on_behalf_of, model, status, summary, finished_at, schedule_job_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		r.ID, r.TenantID, r.AgentUserID, r.TaskID, r.JobID, r.Trigger,
		r.RequestedBy, r.OnBehalfOf, r.Model, r.Status, r.Summary, r.FinishedAt, r.ScheduleJobID)
	if err != nil {
		return fmt.Errorf("inserting agent run: %w", err)
	}
	return nil
}

// countRunsOnTask counts the runs an agent has actually made on a task.
// Refused runs (skipped_*) never ran, so they don't use up the allowance.
func countRunsOnTask(ctx context.Context, q querier, tenantID, agentID, taskID uuid.UUID) (int, error) {
	var n int
	err := q.QueryRow(ctx, `
		SELECT count(*) FROM agent_runs
		WHERE tenant_id = $1 AND agent_user_id = $2 AND task_id = $3
		  AND status NOT IN ('skipped_budget', 'skipped_runs')`,
		tenantID, agentID, taskID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting runs on task: %w", err)
	}
	return n, nil
}

// spendSince totals an agent's cost since a point in time.
func spendSince(ctx context.Context, q querier, tenantID, agentID uuid.UUID, since time.Time) (float64, error) {
	var usd float64
	err := q.QueryRow(ctx, `
		SELECT COALESCE(sum(cost_usd), 0)::float8 FROM agent_runs
		WHERE tenant_id = $1 AND agent_user_id = $2 AND created_at >= $3`,
		tenantID, agentID, since).Scan(&usd)
	if err != nil {
		return 0, fmt.Errorf("totalling agent spend: %w", err)
	}
	return usd, nil
}

// keySourceMixed is agent_runs.key_source for a run whose stretches did
// not all run on the same key.
const keySourceMixed = "mixed"

// markRunStarted flips a run to running and records its session, its model
// and which Anthropic key it runs on (the tenant's own or Kit's global
// one, with the key's last four characters; never the key).
// A run that resumes on a different key than an earlier stretch ran on
// (the tenant added, changed or removed its key while the run waited on a
// card) is recorded as 'mixed', with the latest suffix: its cost sums
// every stretch, so naming one key would misattribute the rest.
// It clears any pending wake: the stretch that starts now reads the task
// as it stands, so it sees whatever the wake was about.
// Only from the two states a run can start from, so a second scheduler
// that claimed the same job loses the race instead of running it twice.
func markRunStarted(ctx context.Context, q querier, tenantID, runID, sessionID uuid.UUID, model string, key anthropic.KeyInfo) (bool, error) {
	tag, err := q.Exec(ctx, `
		UPDATE agent_runs SET status = 'running', session_id = $3, model = $4,
			key_source = CASE WHEN started_at IS NOT NULL AND (key_source <> $5 OR key_suffix <> $6)
				THEN $7 ELSE $5 END,
			key_suffix = $6,
			started_at = COALESCE(started_at, now()), waiting_since = NULL,
			wake_requested_at = NULL, wake_requested_by = NULL
		WHERE tenant_id = $1 AND id = $2 AND status IN ('queued', 'waiting_decision')`,
		tenantID, runID, sessionID, model, string(key.Source), key.Suffix, keySourceMixed)
	if err != nil {
		return false, fmt.Errorf("starting agent run: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// markRunResumed records that a run a dead or stopped Kit process left
// 'running' is being carried on in its own session. It reports false if
// the run is no longer running in that session.
func markRunResumed(ctx context.Context, q querier, tenantID, runID, sessionID uuid.UUID) (bool, error) {
	tag, err := q.Exec(ctx, `
		UPDATE agent_runs SET waiting_since = NULL
		WHERE tenant_id = $1 AND id = $2 AND status = 'running' AND session_id = $3`,
		tenantID, runID, sessionID)
	if err != nil {
		return false, fmt.Errorf("resuming agent run: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// usageDelta is what one stretch of a run (start to finish, or resume to
// finish) spent.
type usageDelta struct {
	In, Out, CacheRead, CacheWrite int
	CostUSD                        float64
	// warned: the unknown-price warning has been logged for this stretch.
	warned bool
}

// addRunUsage adds a stretch's tokens and cost to the run's totals.
func addRunUsage(ctx context.Context, q querier, tenantID, runID uuid.UUID, u usageDelta) error {
	_, err := q.Exec(ctx, `
		UPDATE agent_runs SET input_tokens = input_tokens + $3, output_tokens = output_tokens + $4,
			cache_read_tokens = cache_read_tokens + $5, cache_write_tokens = cache_write_tokens + $6,
			cost_usd = cost_usd + $7
		WHERE tenant_id = $1 AND id = $2`,
		tenantID, runID, u.In, u.Out, u.CacheRead, u.CacheWrite, u.CostUSD)
	if err != nil {
		return fmt.Errorf("recording agent run usage: %w", err)
	}
	return nil
}

// markRunWaiting parks a running run on an approval card.
func markRunWaiting(ctx context.Context, q querier, tenantID, runID uuid.UUID) error {
	_, err := q.Exec(ctx, `
		UPDATE agent_runs SET status = 'waiting_decision', waiting_since = now()
		WHERE tenant_id = $1 AND id = $2 AND status = 'running'`, tenantID, runID)
	if err != nil {
		return fmt.Errorf("parking agent run: %w", err)
	}
	return nil
}

// endRun moves a live run to a terminal status. It reports false when the
// run was already terminal, so two paths racing to end a run (the finish
// tool and the runner) can't both write.
func endRun(ctx context.Context, q querier, tenantID, runID uuid.UUID, status, summary, errText string) (bool, error) {
	tag, err := q.Exec(ctx, `
		UPDATE agent_runs SET status = $3, summary = $4, error = $5, finished_at = now(),
			waiting_since = NULL
		WHERE tenant_id = $1 AND id = $2
		  AND status IN ('queued', 'running', 'waiting_decision')`,
		tenantID, runID, status, summary, errText)
	if err != nil {
		return false, fmt.Errorf("ending agent run: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// requestWake records on a live run that something happened on its task
// while it held the live slot.
func requestWake(ctx context.Context, q querier, tenantID, runID uuid.UUID, by *uuid.UUID) error {
	_, err := q.Exec(ctx, `
		UPDATE agent_runs SET wake_requested_at = now(), wake_requested_by = $3
		WHERE tenant_id = $1 AND id = $2
		  AND status IN ('queued', 'running', 'waiting_decision')`,
		tenantID, runID, by)
	if err != nil {
		return fmt.Errorf("recording pending wake: %w", err)
	}
	return nil
}

// takeWake clears a run's pending wake and reports whether there was one,
// and who asked. Taking it is atomic, so two paths that both end a run
// can't both queue the follow-up.
func takeWake(ctx context.Context, q querier, tenantID, runID uuid.UUID) (bool, *uuid.UUID, error) {
	var by *uuid.UUID
	err := q.QueryRow(ctx, `
		WITH pending AS (
			SELECT id, wake_requested_by FROM agent_runs
			WHERE tenant_id = $1 AND id = $2 AND wake_requested_at IS NOT NULL
			FOR UPDATE
		)
		UPDATE agent_runs r SET wake_requested_at = NULL, wake_requested_by = NULL
		FROM pending WHERE r.tenant_id = $1 AND r.id = pending.id
		RETURNING pending.wake_requested_by`, tenantID, runID).Scan(&by)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("taking pending wake: %w", err)
	}
	return true, by, nil
}

// liveRunsForAgent returns every live run of one agent.
func liveRunsForAgent(ctx context.Context, q querier, tenantID, agentID uuid.UUID) ([]Run, error) {
	rows, err := q.Query(ctx,
		`SELECT `+runColumns+` FROM agent_runs
		 WHERE tenant_id = $1 AND agent_user_id = $2
		   AND status IN ('queued', 'running', 'waiting_decision')`, tenantID, agentID)
	if err != nil {
		return nil, fmt.Errorf("listing agent's live runs: %w", err)
	}
	return collectRuns(rows)
}

// agentJobIDs returns the jobs behind every run an agent still has a row
// for, live or finished: a card it drafted can outlive the run.
func agentJobIDs(ctx context.Context, q querier, tenantID, agentID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := q.Query(ctx, `
		SELECT job_id FROM agent_runs
		WHERE tenant_id = $1 AND agent_user_id = $2 AND job_id IS NOT NULL`, tenantID, agentID)
	if err != nil {
		return nil, fmt.Errorf("listing agent's jobs: %w", err)
	}
	defer rows.Close()
	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning agent job: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// stuckRuns returns runs that have been 'running' for longer than
// olderThan, measured from when their job's claim was last refreshed and
// against the database's own clock (every time compared here was stamped
// by now() in SQL).
func stuckRuns(ctx context.Context, q querier, tenantID uuid.UUID, olderThan time.Duration) ([]Run, error) {
	rows, err := q.Query(ctx,
		`SELECT `+runColumns+` FROM agent_runs
		 WHERE tenant_id = $1 AND status = 'running'
		   AND COALESCE((SELECT j.claimed_at FROM jobs j
		                 WHERE j.tenant_id = agent_runs.tenant_id AND j.id = agent_runs.job_id),
		                (SELECT w.handed_off_at FROM app_agent_workspaces w
		                 WHERE w.tenant_id = agent_runs.tenant_id AND w.run_id = agent_runs.id),
		                started_at, created_at) < now() - $2::interval`, tenantID, olderThan.String())
	if err != nil {
		return nil, fmt.Errorf("listing stuck runs: %w", err)
	}
	return collectRuns(rows)
}
