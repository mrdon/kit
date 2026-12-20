// Package scheduler: lane.go owns the execution pools.
//
// Lanes exist because the reason scheduled work is bounded applies to only
// some of it. Every tenant's agent shares one Anthropic org-wide rate
// limit, so LLM work is held to a small number at once and to fewer still
// per tenant. A calendar sync has no such constraint and spent years queued
// behind one anyway.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// ExecPolicy is how one lane is executed.
//
// Policy hangs off the lane rather than the JobRunner because lane is a
// property of the row, not of job_type: a builtin registration that calls
// the LLM has to share the agent lane's bound even though its handler is
// native Go. ScheduledTask.LLMBound is what puts it there.
type ExecPolicy struct {
	Lane        models.JobLane
	MaxParallel int
	// MaxPerTenant caps how many of the lane's jobs one tenant may have
	// running at once. Zero means no per-tenant cap.
	MaxPerTenant int
	PollInterval time.Duration
}

// Defaults for the agent lane; AGENT_LANE_MAX and AGENT_LANE_PER_TENANT
// override them through ConfigureAgentLane.
const (
	DefaultAgentLaneMax       = 6
	DefaultAgentLanePerTenant = 3
)

// lanePolicies is the execution plan, one entry per lane.
//
// The agent lane runs several LLM jobs at once: named agents hand work to
// each other, and "two posts" is two runs that should not queue behind one
// another. Two things keep that from turning into user-visible 429s on the
// shared Anthropic limit. The per-tenant cap stops one tenant's queue from
// taking every slot (and leaves the rest for interactive Slack and chat
// traffic, which this number never covered). And internal/anthropic now
// retries a 429 or 529, waiting as long as the API's retry-after says.
//
// The function lane is bounded by Postgres and outbound HTTP instead, and
// polls faster so a minute-granularity sweep lands close to its cron minute.
var lanePolicies = []ExecPolicy{
	{
		Lane: models.JobLaneAgent, MaxParallel: DefaultAgentLaneMax,
		MaxPerTenant: DefaultAgentLanePerTenant, PollInterval: 60 * time.Second,
	},
	{Lane: models.JobLaneFunction, MaxParallel: 6, PollInterval: 15 * time.Second},
}

// ConfigureAgentLane sets how many agent-lane jobs run at once, in total
// and per tenant. Call it before New: a scheduler copies the policy when it
// is built. A value below 1 keeps the default, and the per-tenant cap is
// never above the total.
func ConfigureAgentLane(maxParallel, perTenant int) {
	if maxParallel < 1 {
		maxParallel = DefaultAgentLaneMax
	}
	if perTenant < 1 {
		perTenant = DefaultAgentLanePerTenant
	}
	perTenant = min(perTenant, maxParallel)
	for i := range lanePolicies {
		if lanePolicies[i].Lane == models.JobLaneAgent {
			lanePolicies[i].MaxParallel = maxParallel
			lanePolicies[i].MaxPerTenant = perTenant
		}
	}
}

// laneRunner drives one lane: claim what fits, dispatch it, and get back to
// polling without waiting for it to finish.
//
// The previous loop blocked on every claimed job before polling again, so a
// single slow job stalled its whole lane for the job's full duration —
// which is why claiming and waiting are separated here.
type laneRunner struct {
	s      *Scheduler
	policy ExecPolicy
	kick   chan struct{}

	// inFlight is what makes MaxParallel a concurrency bound rather than a
	// per-poll batch size. Claiming MaxParallel every tick regardless of
	// what is still running would let a slow lane accumulate work without
	// limit.
	inFlight atomic.Int64
	// wg exists so tests can wait for a tick's work to finish. Production
	// never waits.
	wg sync.WaitGroup
}

func newLaneRunner(s *Scheduler, policy ExecPolicy) *laneRunner {
	// Buffered so Kick never blocks; extra kicks coalesce into the pending one.
	return &laneRunner{s: s, policy: policy, kick: make(chan struct{}, 1)}
}

// free reports how many more jobs this lane may start right now.
func (l *laneRunner) free() int {
	return l.policy.MaxParallel - int(l.inFlight.Load())
}

// claimAndDispatch runs one poll. tenantIDs scopes the claim for tests; nil
// claims across the fleet, which is what production does.
func (l *laneRunner) claimAndDispatch(ctx context.Context, tenantIDs []uuid.UUID) {
	free := l.free()
	if free <= 0 || !l.s.active() {
		return
	}

	var (
		jobs []models.Job
		err  error
	)
	if tenantIDs != nil {
		jobs, err = models.ClaimDueTasksForTenants(ctx, l.s.pool, tenantIDs, l.policy.Lane, free, l.policy.MaxPerTenant)
	} else {
		jobs, err = models.ClaimDueTasks(ctx, l.s.pool, l.policy.Lane, free, l.policy.MaxPerTenant)
	}
	if err != nil {
		slog.Error("claiming due jobs", "lane", l.policy.Lane, "error", err)
		return
	}

	for i := range jobs {
		l.inFlight.Add(1)
		l.wg.Add(1)
		go func(job models.Job) {
			defer l.wg.Done()
			defer l.inFlight.Add(-1)
			// A runner that panics must fail its own job, not the process:
			// this goroutine has nothing above it to catch the panic.
			defer l.failPanickedJob(ctx, &job)
			// jobCtx ends when the claim is lost, so a job that no longer
			// owns its row stops working on it.
			jobCtx, lost := context.WithCancelCause(ctx)
			defer lost(nil)
			stop := l.heartbeat(ctx, &job, lost)
			defer stop()
			l.s.dispatchTask(jobCtx, &job)
		}(jobs[i])
	}
}

// failPanickedJob turns a panic in a job's runner into a logged failure of
// that one job: the row is handed back deferred, with the panic as its
// error, so it is neither lost nor re-claimed in a hot loop.
func (l *laneRunner) failPanickedJob(ctx context.Context, job *models.Job) {
	p := recover()
	if p == nil {
		return
	}
	slog.Error("job runner panicked", "job_id", job.ID, "job_type", job.JobType,
		"tenant_id", job.TenantID, "panic", p, "stack", string(debug.Stack()))
	rctx, cancel := releaseCtx(ctx)
	defer cancel()
	if err := models.DeferClaimedJob(rctx, l.s.pool, job.TenantID, job.ID, job.ClaimToken,
		fmt.Sprintf("the runner panicked: %v", p)); err != nil {
		slog.Error("deferring a job whose runner panicked", "job_id", job.ID, "error", err)
	}
}

// drain waits for everything this lane has started. Tests only.
func (l *laneRunner) drain() { l.wg.Wait() }

// run polls until ctx ends.
func (l *laneRunner) run(ctx context.Context) {
	ticker := time.NewTicker(l.policy.PollInterval)
	defer ticker.Stop()

	poll := func() {
		l.claimAndDispatch(ctx, nil)
		// Reset so a kick both runs now AND pushes the next natural tick a
		// full interval out, guaranteeing ≥ PollInterval between polls.
		ticker.Reset(l.policy.PollInterval)
	}

	poll()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			poll()
		case <-l.kick:
			poll()
		}
	}
}

// heartbeatInterval is how often a running job's claim is refreshed. Well
// inside models.JobStaleAfter, so a job that is really running never looks
// abandoned. A variable so tests can shorten it.
var heartbeatInterval = time.Minute

// heartbeatTimeout bounds one heartbeat write. Without it a heartbeat
// stuck behind an exhausted pool blocks for good, the claim goes stale
// unnoticed, and a second scheduler runs the job alongside this one.
const heartbeatTimeout = 10 * time.Second

// ErrClaimLost is the cancellation cause of a job's context when its
// scheduler can no longer show the claim is its own.
var ErrClaimLost = errors.New("job claim lost")

// claimLostAfter is how long a claim may go without a successful
// heartbeat before this process gives it up. It is short of
// models.JobStaleAfter by two beats, so the job has been told to stop
// before anyone else is allowed to take the row.
func claimLostAfter() time.Duration {
	return max(models.JobStaleAfter-2*heartbeatInterval, heartbeatInterval)
}

// heartbeat keeps a claimed job's claimed_at fresh for as long as this
// process is running it, and returns the function that stops it. When the
// process dies the refreshing stops with it, which is how everyone else
// can tell the job was abandoned rather than slow.
//
// It also notices the claim being lost, and calls lost: at once when the
// row is no longer running under this claim (it was recovered, re-claimed
// or finished elsewhere), and after claimLostAfter of failed writes, when
// the row may have been taken and this process cannot tell.
func (l *laneRunner) heartbeat(ctx context.Context, job *models.Job, lost context.CancelCauseFunc) (stop func()) {
	done := make(chan struct{})
	// Read once, here: the goroutine below outlives the caller's defer by
	// a moment, and tests change these between jobs.
	hb := beatClock{every: heartbeatInterval, lostAfter: claimLostAfter(), goneGrace: claimGoneGrace, lastOK: time.Now()}
	go func() {
		ticker := time.NewTicker(hb.every)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				switch l.beat(ctx, job, &hb) {
				case beatHeld:
					continue
				case beatGone:
					// A job that has just recorded its own completion
					// no longer holds the row either. Give it a moment
					// to return before calling that a lost claim.
					select {
					case <-done:
						return
					case <-time.After(hb.goneGrace):
					}
					slog.Error("job claim is gone; stopping the job", "job_id", job.ID, "job_type", job.JobType)
				case beatFailing:
				}
				lost(ErrClaimLost)
				return
			}
		}
	}()
	return func() { close(done) }
}

// beatClock is one job's heartbeat timing.
type beatClock struct {
	every     time.Duration
	lostAfter time.Duration
	goneGrace time.Duration
	lastOK    time.Time
}

// claimGoneGrace is how long a job whose row is no longer under its claim
// is given to return on its own, which it does when the row was released
// by the job's own completion write. A variable so tests can shorten it.
var claimGoneGrace = time.Second

// releaseTimeout bounds a job's post-run bookkeeping writes.
const releaseTimeout = 30 * time.Second

// releaseCtx returns the context a job's completion is recorded on. It
// outlives the job's own context, which is cancelled when the claim looks
// lost and at shutdown: a job that ran to the end must still be able to
// say so, or the row is recovered and the job runs again. The claim-token
// fence on every such write is what makes that safe when the claim really
// is gone.
func releaseCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
}

// cutShort reports a run that did not finish because its own context was
// cancelled under it: the claim looked lost (a database blip took the
// heartbeats) or the process is stopping. Such a run has no outcome to
// record. Writing one, on the detached context, marked a one-time job
// completed with "context canceled" and it never ran again.
func cutShort(ctx context.Context, runErr error) bool {
	return runErr != nil && ctx.Err() != nil
}

// leaveForRecovery leaves a cut-short job's row as it is, 'running'
// under its claim, for the stuck-row sweep to hand back and run again.
func leaveForRecovery(job models.Job, runErr error) {
	slog.Warn("job cut short before it finished; left for recovery", "job_id", job.ID, "job_type", job.JobType, "error", runErr)
}

// beatResult is what one heartbeat showed.
type beatResult int

const (
	beatHeld    beatResult = iota // the claim stands (or nothing can be concluded)
	beatGone                      // the row is no longer running under this claim
	beatFailing                   // heartbeats have failed for too long to trust it
)

// beat sends one heartbeat and reports whether the claim still stands.
func (l *laneRunner) beat(ctx context.Context, job *models.Job, hb *beatClock) beatResult {
	bctx, cancel := context.WithTimeout(ctx, min(heartbeatTimeout, hb.every))
	defer cancel()
	held, err := models.HeartbeatJob(bctx, l.s.pool, job.TenantID, job.ID, job.ClaimToken)
	switch {
	case ctx.Err() != nil:
		return beatHeld // shutting down; nothing to conclude
	case err != nil:
		if time.Since(hb.lastOK) < hb.lostAfter {
			slog.Warn("job heartbeat failed", "job_id", job.ID, "error", err)
			return beatHeld
		}
		slog.Error("job heartbeat failing for too long; giving up the claim",
			"job_id", job.ID, "since", time.Since(hb.lastOK).Round(time.Second), "error", err)
		return beatFailing
	case !held:
		return beatGone
	}
	hb.lastOK = time.Now()
	return beatHeld
}
