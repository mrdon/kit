package scheduler

// Claims under pressure: many claimers at once, two schedulers on one
// database, a heartbeat that cannot get through, a decision answered
// while its job is still running, and the first minutes after a deploy.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
)

// extraPool is a second connection pool on the test database, standing in
// for another Kit process.
func extraPool(t *testing.T, maxConns int32) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(testdb.URL())
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = maxConns
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// shortenClocks makes heartbeats and staleness fast enough to test.
func shortenClocks(t *testing.T, beat, stale time.Duration) {
	t.Helper()
	origB, origS := heartbeatInterval, models.JobStaleAfter
	heartbeatInterval, models.JobStaleAfter = beat, stale
	t.Cleanup(func() { heartbeatInterval, models.JobStaleAfter = origB, origS })
}

// otherScheduler is a second scheduler on its own pool whose recovery is
// kept to this fixture's tenant, so its short stale cutoff never touches
// another package's running fixtures in the shared database.
func (f *registryFixture) otherScheduler(pool *pgxpool.Pool) *Scheduler {
	return &Scheduler{pool: pool, recoverTenants: []uuid.UUID{f.tenant.ID}}
}

func agentLane(s *Scheduler, width int) *laneRunner {
	return newLaneRunner(s, ExecPolicy{
		Lane: models.JobLaneAgent, MaxParallel: width, MaxPerTenant: min(3, width), PollInterval: time.Hour,
	})
}

// 30 claimers over 3 pools, two tenants with 10 due agent-lane rows each,
// cap 3 per tenant: never more than the cap running, no row claimed twice.
func TestClaimPerTenantCapHoldsUnderConcurrency(t *testing.T) {
	a := newRegistryFixture(t)
	b := newRegistryFixture(t)
	for i := range 10 {
		RegisterScheduledTask(ScheduledTask{
			Key: fmt.Sprintf("test.cap.%d", i), Description: "LLM work", DefaultCron: "*/5 * * * *",
			LLMBound: true, Run: noopRun,
		})
	}
	a.reconcile(t)
	b.reconcile(t)
	a.backdate(t, 5)
	b.backdate(t, 1)
	both := []uuid.UUID{a.tenant.ID, b.tenant.ID}
	pools := []*pgxpool.Pool{extraPool(t, 10), extraPool(t, 10), extraPool(t, 10)}

	for round := range 5 {
		var (
			mu    sync.Mutex
			got   = map[uuid.UUID]int{}
			seen  = map[uuid.UUID]int{}
			start = make(chan struct{})
			wg    sync.WaitGroup
		)
		for i := range 30 {
			wg.Add(1)
			go func(p *pgxpool.Pool) {
				defer wg.Done()
				<-start
				jobs, err := models.ClaimDueTasksForTenants(context.Background(), p, both, models.JobLaneAgent, 6, 3)
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				mu.Lock()
				for _, j := range jobs {
					got[j.TenantID]++
					seen[j.ID]++
				}
				mu.Unlock()
			}(pools[i%3])
		}
		close(start)
		wg.Wait()
		for id, n := range seen {
			if n > 1 {
				t.Errorf("round %d: job %s claimed %d times", round, id, n)
			}
		}
		for _, tid := range both {
			var running int
			if err := a.pool.QueryRow(a.ctx, `SELECT count(*) FROM jobs WHERE tenant_id=$1 AND status='running'`, tid).Scan(&running); err != nil {
				t.Fatal(err)
			}
			if running > 3 {
				t.Errorf("round %d: tenant %s has %d running, cap 3", round, tid, running)
			}
			want := 1 // the slot freed below
			if round == 0 {
				want = 3
			}
			if got[tid] != want {
				t.Errorf("round %d: tenant %s claimed %d, want exactly %d", round, tid, got[tid], want)
			}
		}
		// Finish one running job per tenant so the next round has one slot.
		for _, tid := range both {
			if _, err := a.pool.Exec(a.ctx, `
				UPDATE jobs SET status='active', next_run_at = now() + interval '1 hour', claimed_at = NULL, claim_token = NULL
				WHERE id = (SELECT id FROM jobs WHERE tenant_id=$1 AND status='running' LIMIT 1)`, tid); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The uncapped (function lane) claim under the same pressure: SKIP LOCKED
// alone must keep a row from being claimed twice.
func TestClaimUncappedNeverClaimsARowTwice(t *testing.T) {
	a := newRegistryFixture(t)
	for i := range 24 {
		RegisterScheduledTask(ScheduledTask{
			Key: fmt.Sprintf("test.fn.%d", i), Description: "fn work", DefaultCron: "*/5 * * * *", Run: noopRun,
		})
	}
	a.reconcile(t)
	a.backdate(t, 5)
	pools := []*pgxpool.Pool{extraPool(t, 10), extraPool(t, 10), extraPool(t, 10)}
	var (
		mu    sync.Mutex
		seen  = map[uuid.UUID]int{}
		start = make(chan struct{})
		wg    sync.WaitGroup
	)
	for i := range 12 {
		wg.Add(1)
		go func(p *pgxpool.Pool) {
			defer wg.Done()
			<-start
			jobs, err := models.ClaimDueTasksForTenants(context.Background(), p, []uuid.UUID{a.tenant.ID}, models.JobLaneFunction, 6, 0)
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			mu.Lock()
			for _, j := range jobs {
				seen[j.ID]++
			}
			mu.Unlock()
		}(pools[i%3])
	}
	close(start)
	wg.Wait()
	for id, n := range seen {
		if n > 1 {
			t.Errorf("job %s claimed %d times", id, n)
		}
	}
	if len(seen) == 0 {
		t.Error("nothing was claimed")
	}
}

// Two schedulers on one database. A runs a long, healthy job and
// heartbeats it; B recovers and claims as fast as it can and never gets it.
func TestTwoSchedulers_HealthyLongJobRunsOnce(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterJobRunner(&builtinRunner{s: f.sched})
	t.Cleanup(func() { ClearJobRunnerForTest(string(models.JobTypeBuiltin)) })
	shortenClocks(t, 20*time.Millisecond, 400*time.Millisecond)

	release := make(chan struct{})
	started := registerSlowAgentJobs("test.two", 1, release)
	f.reconcile(t)
	f.backdate(t, 1)
	tenants := []uuid.UUID{f.tenant.ID}

	laneA := agentLane(f.sched, 6)
	laneA.claimAndDispatch(f.ctx, tenants)
	waitFor(t, func() bool { return started.Load() == 1 }, "start")

	schedB := f.otherScheduler(extraPool(t, 4))
	laneB := agentLane(schedB, 6)
	deadline := time.Now().Add(1200 * time.Millisecond)
	for time.Now().Before(deadline) {
		schedB.recoverStuck(f.ctx)
		laneB.claimAndDispatch(f.ctx, tenants)
		time.Sleep(10 * time.Millisecond)
	}
	if n := started.Load(); n != 1 {
		t.Errorf("healthy heartbeated job started %d times with a second scheduler recovering", n)
	}
	close(release)
	laneA.drain()
	laneB.drain()
}
