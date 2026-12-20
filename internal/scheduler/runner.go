// Package scheduler: runner.go defines the JobRunner abstraction — the
// pluggable dispatch point for each job_type. The scheduler's claim loop
// fetches a job from the jobs table under SKIP LOCKED, then looks up a
// JobRunner by job_type and hands off. This lets new job_types (builder
// scripts today; anything else later) plug into the same claim + cron
// infrastructure without branching inside scheduler.go.
//
// Registration is a process-global map keyed by job_type. Production wires
// the agent + builtin runners from scheduler.Start, and app code (builder)
// registers its own runner at Init time. Tests swap runners in and out via
// Register/ClearForTest.
package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
)

// JobRunner dispatches a claimed job. One implementation per job_type.
// Run is expected to handle its own audit/next_run_at bookkeeping because
// the bookkeeping differs per type (agent runs open a session, builtin
// runs call a native handler). The scheduler only owns claim + dispatch.
type JobRunner interface {
	JobType() string
	Run(ctx context.Context, job *models.Job) error
}

// runnerRegistry guards the process-global runner map. Last registration
// wins; this is intentional so tests can swap runners in and out without
// process restart.
var (
	runnerMu   sync.RWMutex
	runnerByTT = map[string]JobRunner{}
)

// RegisterJobRunner installs (or replaces) the runner for a job_type.
// Idempotent; callers don't need to check whether one is already set.
// Nil r is a no-op — use ClearJobRunnerForTest to remove a registration.
func RegisterJobRunner(r JobRunner) {
	if r == nil {
		return
	}
	runnerMu.Lock()
	defer runnerMu.Unlock()
	runnerByTT[r.JobType()] = r
}

// ClearJobRunnerForTest removes a job_type's runner registration.
// Exclusive to tests — production code never unregisters a runner.
func ClearJobRunnerForTest(jobType string) {
	runnerMu.Lock()
	defer runnerMu.Unlock()
	delete(runnerByTT, jobType)
}

// runnerFor returns the runner for a given job_type, or nil if none is
// registered. The claim loop logs a warning and skips rows with no runner
// (rather than marking them in error) so a rolling deploy where the new
// binary starts before the builder app's Init runs doesn't permanently
// break scheduled rows.
func runnerFor(jobType string) JobRunner {
	runnerMu.RLock()
	defer runnerMu.RUnlock()
	return runnerByTT[jobType]
}

// RunJobNow executes one already-loaded job through its registered runner,
// synchronously and outside the claim loop. This is the manual-trigger path
// (the run_job tool); callers must have authorized the request themselves.
//
// Exists so no surface has to re-implement dispatch. The MCP tool used to
// special-case builtin jobs and let every other non-agent type fall through
// to the agent path, which meant a scheduled builder script triggered by
// hand ran as if its description were an LLM prompt.
func RunJobNow(ctx context.Context, job *models.Job) error {
	r := runnerFor(string(job.JobType))
	if r == nil {
		return fmt.Errorf("no runner registered for job type %q", job.JobType)
	}
	// A manual run claims nothing, whatever claim the loaded row carries:
	// its bookkeeping must not be taken for the claim holder's.
	manual := *job
	manual.ClaimToken = nil
	return r.Run(llmkeys.StampTenant(ctx, job.TenantID), &manual)
}

// dispatchTask resolves the runner and invokes Run. Returns an error only
// when no runner is registered; Run-returned errors are logged by the
// runner itself (which knows the right audit context) and swallowed here.
func (s *Scheduler) dispatchTask(ctx context.Context, job *models.Job) {
	r := runnerFor(string(job.JobType))
	if r == nil {
		// Returning the row due now would claim it again every tick; retiring
		// it would let the old binary in a rolling deploy switch off a job
		// type only the new binary knows. Defer it an hour instead.
		slog.Warn("no job runner for job_type; deferring the row", "job_id", job.ID, "job_type", job.JobType)
		s.deferJobWithoutRunner(ctx, *job)
		return
	}
	// A job is one tenant's work, whichever runner takes it: any model
	// call it makes goes out on that tenant's Anthropic key if it has one.
	ctx = llmkeys.Stamp(ctx, s.pool, s.enc, job.TenantID)
	if err := r.Run(ctx, job); err != nil {
		slog.Error("job runner failed", "job_id", job.ID, "job_type", job.JobType, "error", err)
	}
}

// deferJobWithoutRunner hands back a claimed job no runner can take, due
// again in an hour with the reason in last_error: not lost, not hot-looped.
func (s *Scheduler) deferJobWithoutRunner(ctx context.Context, job models.Job) {
	ctx, cancel := releaseCtx(ctx)
	defer cancel()
	if err := models.DeferClaimedJob(ctx, s.pool, job.TenantID, job.ID, job.ClaimToken,
		fmt.Sprintf("no runner for job type %s", job.JobType)); err != nil {
		slog.Error("deferring a job with no runner", "job_id", job.ID, "error", err)
	}
}

// returnClaimedTaskToActive un-claims a job (status=running → active)
// without advancing next_run_at. Used when dispatch can't find a runner —
// we want the job re-tried on the next tick once the runner is wired,
// not wedged in 'running' until the stuck-row sweep finds it
// (models.JobStaleAfter).
func (s *Scheduler) returnClaimedTaskToActive(ctx context.Context, job models.Job) {
	ctx, cancel := releaseCtx(ctx)
	defer cancel()
	if err := models.UnclaimJob(ctx, s.pool, job.TenantID, job.ID, job.ClaimToken, job.ResumeSessionID); err != nil {
		slog.Error("returning unclaimed job to active", "job_id", job.ID, "error", err)
	}
}
