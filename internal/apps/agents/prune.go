package agents

// Housekeeping, declared with the scheduler registry: expiring approvals
// nobody answered, and pruning what old runs left behind.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
)

const (
	// ApprovalExpiry is how long a run waits on an approval card before
	// the card is cancelled and the task blocked.
	ApprovalExpiry = 7 * 24 * time.Hour
	// TranscriptRetention is how long a finished run keeps its transcript
	// (session_events) and its jobs row.
	TranscriptRetention = 7 * 24 * time.Hour
	// RunRetention is how long the agent_runs audit row itself is kept.
	RunRetention = 90 * 24 * time.Hour
	// StuckRunAfter is how long a run may stay 'running' since its job's
	// claim was last refreshed before the sweep decides it was cut off.
	// The scheduler heartbeats a job it is running every minute, however
	// long the stretch, so a claim this old has no process behind it.
	//
	// This sweep is the second line. The first is the scheduler: it hands
	// an abandoned job back within minutes (models.JobStaleAfter), the
	// runner finds the run still 'running' and ends it as interrupted
	// (preflight). The sweep catches a run whose job row is gone or was
	// released without the run being ended.
	StuckRunAfter = 15 * time.Minute
)

// registerSchedule declares the app's recurring work. Called from Init.
func (a *AgentsApp) registerSchedule() {
	scheduler.RegisterScheduledTask(scheduler.ScheduledTask{
		Key:         "agents.expire_approvals",
		Description: "Cancel agent approval cards nobody answered, and fail agent runs that were cut off",
		DefaultCron: "17 * * * *",
		AppliesTo:   a.hasAgents,
		Run: func(ctx context.Context, job models.Job) error {
			now := time.Now()
			_, expireErr := a.svc.ExpireWaitingRuns(ctx, job.TenantID, now.Add(-ApprovalExpiry))
			_, stuckErr := a.svc.FailStuckRuns(ctx, job.TenantID, StuckRunAfter)
			// After the two above, so a run they just ended is collected.
			return errors.Join(expireErr, stuckErr, a.svc.CollectSignals(ctx, job.TenantID))
		},
	})
	scheduler.RegisterScheduledTask(scheduler.ScheduledTask{
		Key:         "agents.prune",
		Description: "Prune old agent run transcripts",
		DefaultCron: "41 3 * * *",
		AppliesTo:   a.hasAgents,
		Run: func(ctx context.Context, job models.Job) error {
			// Signals are read from the transcripts and jobs this deletes.
			if err := a.svc.CollectSignals(ctx, job.TenantID); err != nil {
				return fmt.Errorf("collecting signals before pruning: %w", err)
			}
			now := time.Now()
			res, err := Prune(ctx, a.pool, job.TenantID, now.Add(-TranscriptRetention), now.Add(-RunRetention))
			if err == nil && res.any() {
				slog.Info("pruned agent runs", "tenant_id", job.TenantID, "events", res.Events,
					"jobs", res.Jobs, "runs", res.Runs)
			}
			return err
		},
	})
}

// hasAgents reports whether a tenant has ever had an agent. Deleted ones
// count: their runs still need pruning.
func (a *AgentsApp) hasAgents(ctx context.Context, tenantID uuid.UUID) bool {
	if a.pool == nil {
		return false
	}
	var ok bool
	err := a.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM agent_profiles WHERE tenant_id = $1)`, tenantID).Scan(&ok)
	return err == nil && ok
}

// ExpireWaitingRuns ends every run of a tenant that has waited on an
// approval card since before the cutoff: the card is cancelled, the run
// fails as expired, and the task is blocked with a comment saying so.
func (s *AgentService) ExpireWaitingRuns(ctx context.Context, tenantID uuid.UUID, waitingBefore time.Time) (int, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+runColumns+` FROM agent_runs
		 WHERE tenant_id = $1 AND status = 'waiting_decision' AND waiting_since < $2`,
		tenantID, waitingBefore)
	if err != nil {
		return 0, fmt.Errorf("listing expired waiting runs: %w", err)
	}
	runs, err := collectRuns(rows)
	if err != nil {
		return 0, err
	}
	var errs []error
	expired := 0
	for _, r := range runs {
		ok, err := s.expireRun(ctx, &r)
		if err != nil {
			errs = append(errs, fmt.Errorf("expiring run %s: %w", r.ID, err))
			continue
		}
		if ok {
			expired++
		}
	}
	return expired, errors.Join(errs...)
}

func (s *AgentService) expireRun(ctx context.Context, r *Run) (bool, error) {
	if r.JobID != nil {
		if _, err := cards.CancelPendingForJob(ctx, r.TenantID, *r.JobID); err != nil {
			return false, err
		}
	}
	days := int(ApprovalExpiry.Hours() / 24)
	return s.endWithNote(ctx, r, StatusFailed, "", "approval expired",
		fmt.Sprintf("An approval this task was waiting on went unanswered for %d days, so it was cancelled and the action was not taken.", days),
		"Approval expired")
}

// PruneResult counts what one prune pass deleted.
type PruneResult struct {
	Events int64
	Jobs   int64
	Runs   int64
}

func (r PruneResult) any() bool { return r.Events+r.Jobs+r.Runs > 0 }

// Prune deletes what a tenant's old runs left behind: transcripts and jobs
// rows of runs that finished before transcriptsBefore, and the agent_runs
// rows of runs that finished before runsBefore.
//
// A live run is never touched, however old: one waiting on an approval
// card keeps its transcript and its job until the card is answered or
// expires, because approving it resumes that session through that job.
// A finished run's job is also kept while a card it drafted is still
// pending: the card's link to the job is how its answer finds the task
// and how the tool it would run is checked against the agent's grants.
// Session rows are kept; memories and decisions point at them.
func Prune(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, transcriptsBefore, runsBefore time.Time) (PruneResult, error) {
	var res PruneResult
	tag, err := pool.Exec(ctx, `
		DELETE FROM session_events
		WHERE tenant_id = $1 AND session_id IN (
			SELECT session_id FROM agent_runs
			WHERE tenant_id = $1 AND session_id IS NOT NULL
			  AND status NOT IN ('queued', 'running', 'waiting_decision')
			  AND finished_at < $2)`,
		tenantID, transcriptsBefore)
	if err != nil {
		return res, fmt.Errorf("pruning agent run transcripts: %w", err)
	}
	res.Events = tag.RowsAffected()

	keep, err := liveJobIDs(ctx, pool, tenantID)
	if err != nil {
		return res, err
	}
	carded, err := cards.PendingOriginJobs(ctx, tenantID)
	if err != nil {
		return res, err
	}
	keep = append(keep, carded...)
	if res.Jobs, err = models.PruneAgentTaskJobs(ctx, pool, tenantID, transcriptsBefore, keep); err != nil {
		return res, err
	}

	tag, err = pool.Exec(ctx, `
		DELETE FROM agent_runs
		WHERE tenant_id = $1 AND status NOT IN ('queued', 'running', 'waiting_decision')
		  AND COALESCE(finished_at, created_at) < $2`,
		tenantID, runsBefore)
	if err != nil {
		return res, fmt.Errorf("pruning agent runs: %w", err)
	}
	res.Runs = tag.RowsAffected()
	return res, nil
}

// liveJobIDs returns the jobs of a tenant's live runs.
func liveJobIDs(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := pool.Query(ctx, `
		SELECT job_id FROM agent_runs
		WHERE tenant_id = $1 AND job_id IS NOT NULL
		  AND status IN ('queued', 'running', 'waiting_decision')`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("listing live run jobs: %w", err)
	}
	defer rows.Close()
	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning live run job: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
