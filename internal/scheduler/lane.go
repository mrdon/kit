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
	"log/slog"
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
			stop := l.heartbeat(ctx, &job)
			defer stop()
			l.s.dispatchTask(ctx, &job)
		}(jobs[i])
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

// heartbeat keeps a claimed job's claimed_at fresh for as long as this
// process is running it, and returns the function that stops it. When the
// process dies the refreshing stops with it, which is how everyone else
// can tell the job was abandoned rather than slow.
func (l *laneRunner) heartbeat(ctx context.Context, job *models.Job) (stop func()) {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := models.HeartbeatJob(ctx, l.s.pool, job.TenantID, job.ID); err != nil && ctx.Err() == nil {
					slog.Warn("job heartbeat failed", "job_id", job.ID, "error", err)
				}
			}
		}
	}()
	return func() { close(done) }
}
