// Package scheduler: lane_test.go pins lane isolation — the reason lanes
// exist. Before them, a single claim loop ordered by next_run_at with LIMIT 1
// meant one long agent run held up every other kind of scheduled work in the
// entire fleet.
package scheduler

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// TestLaneBoundsConcurrencyNotBatchSize pins what MaxParallel means. Claiming
// MaxParallel rows every poll regardless of what is still running would let a
// lane with slow jobs accumulate work without limit; the in-flight count is
// what makes it a ceiling on concurrent work instead.
func TestLaneBoundsConcurrencyNotBatchSize(t *testing.T) {
	f := newRegistryFixture(t)

	// dispatchTask resolves a runner by job_type; the fixture's bare
	// Scheduler has none registered.
	RegisterJobRunner(&builtinRunner{s: f.sched})
	t.Cleanup(func() { ClearJobRunnerForTest(string(models.JobTypeBuiltin)) })

	var started atomic.Int64
	release := make(chan struct{})
	for _, key := range []string{"test.slow.a", "test.slow.b", "test.slow.c"} {
		RegisterScheduledTask(ScheduledTask{
			Key: key, Description: "Slow " + key, DefaultCron: "*/5 * * * *",
			Run: func(context.Context, models.Job) error {
				started.Add(1)
				<-release
				return nil
			},
		})
	}
	f.reconcile(t)
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE jobs SET next_run_at = now() - interval '1 minute'
		WHERE tenant_id = $1 AND builtin_key IS NOT NULL
	`, f.tenant.ID); err != nil {
		t.Fatalf("backdating: %v", err)
	}

	lane := newLaneRunner(f.sched, ExecPolicy{
		Lane: models.JobLaneFunction, MaxParallel: 2, PollInterval: time.Hour,
	})

	lane.claimAndDispatch(f.ctx, []uuid.UUID{f.tenant.ID})
	waitFor(t, func() bool { return started.Load() == 2 }, "two jobs to start")

	// A second poll while both slots are occupied must claim nothing.
	lane.claimAndDispatch(f.ctx, []uuid.UUID{f.tenant.ID})
	if free := lane.free(); free != 0 {
		t.Fatalf("free = %d while at capacity, want 0", free)
	}
	if n := started.Load(); n != 2 {
		t.Fatalf("%d jobs started while MaxParallel is 2 — batch size, not a bound", n)
	}

	close(release)
	lane.drain()

	// With the slots freed, the third row is picked up.
	lane.claimAndDispatch(f.ctx, []uuid.UUID{f.tenant.ID})
	waitFor(t, func() bool { return started.Load() == 3 }, "the third job to start")
	lane.drain()
}

// waitFor polls cond until it holds or the test times out.
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestClaimIsLaneIsolated asserts each lane claims only its own rows, so a
// saturated agent lane is invisible to the function lane.
//
// Claims are tenant-scoped: the production query is global, and a shared test
// Postgres would otherwise hand us other packages' fixtures.
func TestClaimIsLaneIsolated(t *testing.T) {
	f := newRegistryFixture(t)

	// A function-lane row, via the registry.
	RegisterScheduledTask(ScheduledTask{
		Key: "test.lane.function", Description: "Function work",
		DefaultCron: "*/5 * * * *", Run: noopRun,
	})
	// An agent-lane row. LLMBound is what puts native work in the
	// LLM-bounded lane, and is the routing most at risk of silently
	// regressing.
	RegisterScheduledTask(ScheduledTask{
		Key: "test.lane.agent", Description: "LLM work",
		DefaultCron: "*/5 * * * *", LLMBound: true, Run: noopRun,
	})
	f.reconcile(t)

	// Both are due now. FirstRegistryRun deliberately pushes a new row's
	// first run past a grace window, so backdate to make them claimable.
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE jobs SET next_run_at = now() - interval '1 minute'
		WHERE tenant_id = $1 AND builtin_key IS NOT NULL
	`, f.tenant.ID); err != nil {
		t.Fatalf("backdating: %v", err)
	}

	agentClaimed, err := models.ClaimDueTasksForTenant(f.ctx, f.pool, f.tenant.ID, models.JobLaneAgent, 10)
	if err != nil {
		t.Fatalf("claiming agent lane: %v", err)
	}
	if len(agentClaimed) != 1 {
		t.Fatalf("agent lane claimed %d rows, want 1", len(agentClaimed))
	}
	if *agentClaimed[0].BuiltinKey != "test.lane.agent" {
		t.Errorf("agent lane claimed %q", *agentClaimed[0].BuiltinKey)
	}

	// The agent lane is now saturated — its row is 'running'. The function
	// lane must be entirely unaffected.
	fnClaimed, err := models.ClaimDueTasksForTenant(f.ctx, f.pool, f.tenant.ID, models.JobLaneFunction, 10)
	if err != nil {
		t.Fatalf("claiming function lane: %v", err)
	}
	if len(fnClaimed) != 1 {
		t.Fatalf("function lane claimed %d rows, want 1 — a busy agent lane must not starve it", len(fnClaimed))
	}
	if *fnClaimed[0].BuiltinKey != "test.lane.function" {
		t.Errorf("function lane claimed %q", *fnClaimed[0].BuiltinKey)
	}
}

// TestClaimStampsClaimedAt guards the stuck-row recovery fix: a row that has
// never completed has last_run_at NULL, so recovery has to age off
// claimed_at or it treats every new row as infinitely stale.
func TestClaimStampsClaimedAt(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterScheduledTask(ScheduledTask{
		Key: "test.claimed.at", Description: "Never run",
		DefaultCron: "*/5 * * * *", Run: noopRun,
	})
	f.reconcile(t)
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE jobs SET next_run_at = now() - interval '1 minute'
		WHERE tenant_id = $1 AND builtin_key = 'test.claimed.at'
	`, f.tenant.ID); err != nil {
		t.Fatalf("backdating: %v", err)
	}

	claimed, err := models.ClaimDueTasksForTenant(f.ctx, f.pool, f.tenant.ID, models.JobLaneFunction, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v (%d rows)", err, len(claimed))
	}
	if claimed[0].ClaimedAt == nil {
		t.Fatal("claimed_at not stamped; recovery would treat this row as stale")
	}
	if claimed[0].LastRunAt != nil {
		t.Fatal("fixture assumption broken: row should never have run")
	}

	// A generous cutoff must leave the just-claimed row alone.
	if _, err := models.RecoverStuckTasks(f.ctx, f.pool, time.Hour); err != nil {
		t.Fatalf("recover: %v", err)
	}
	row := f.row(t, "test.claimed.at")
	if row.Status != models.JobStatusRunning {
		t.Errorf("status = %q, want running — recovery reset a freshly-claimed row", row.Status)
	}
}

// registerSlowAgentJobs registers n LLM-bound tasks that block until
// release is closed, and returns a counter of how many have started.
// LLMBound is what puts them in the agent lane.
func registerSlowAgentJobs(prefix string, n int, release <-chan struct{}) *atomic.Int64 {
	var started atomic.Int64
	for i := range n {
		RegisterScheduledTask(ScheduledTask{
			Key: fmt.Sprintf("%s.%d", prefix, i), Description: "Slow LLM work", DefaultCron: "*/5 * * * *",
			LLMBound: true,
			Run: func(context.Context, models.Job) error {
				started.Add(1)
				<-release
				return nil
			},
		})
	}
	return &started
}

// backdate makes a fixture's registry rows due, oldest first by an offset
// in minutes so claim order is predictable.
func (f *registryFixture) backdate(t *testing.T, minutesAgo int) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE jobs SET next_run_at = now() - make_interval(mins => $2)
		WHERE tenant_id = $1 AND builtin_key IS NOT NULL
	`, f.tenant.ID, minutesAgo); err != nil {
		t.Fatalf("backdating: %v", err)
	}
}

// TestAgentLaneRunsATenantsJobsInParallelUpToItsCap pins both halves of the
// agent lane's per-tenant cap. Jobs owned by one user (which is what
// several runs of one named agent are) run side by side rather than one
// after another, and a tenant with more due than its cap gets the cap and
// no more, however many slots the lane has free.
func TestAgentLaneRunsATenantsJobsInParallelUpToItsCap(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterJobRunner(&builtinRunner{s: f.sched})
	t.Cleanup(func() { ClearJobRunnerForTest(string(models.JobTypeBuiltin)) })

	release := make(chan struct{})
	started := registerSlowAgentJobs("test.cap", 5, release)
	f.reconcile(t)
	f.backdate(t, 1)

	lane := newLaneRunner(f.sched, ExecPolicy{
		Lane: models.JobLaneAgent, MaxParallel: 6, MaxPerTenant: 3, PollInterval: time.Hour,
	})
	tenants := []uuid.UUID{f.tenant.ID}

	lane.claimAndDispatch(f.ctx, tenants)
	waitFor(t, func() bool { return started.Load() == 3 }, "three jobs to be running at once")

	// Three lane slots are still free, but the tenant is at its cap.
	lane.claimAndDispatch(f.ctx, tenants)
	time.Sleep(50 * time.Millisecond)
	if n := started.Load(); n != 3 {
		t.Fatalf("%d of the tenant's jobs running with a per-tenant cap of 3", n)
	}
	if free := lane.free(); free != 3 {
		t.Fatalf("lane free = %d, want 3: the cap is per tenant, not the lane's bound", free)
	}

	close(release)
	lane.drain()

	// With the tenant's slots freed, the rest are picked up.
	lane.claimAndDispatch(f.ctx, tenants)
	waitFor(t, func() bool { return started.Load() == 5 }, "the remaining two jobs to start")
	lane.drain()
}

// TestAgentLaneSecondTenantIsNotStarvedByTheFirst pins the fairness the
// cap exists for. One tenant has a long, older queue; another has a short,
// newer one. Oldest-first claiming would give every free slot to the
// first. The claim takes from the tenant with the least in flight first.
func TestAgentLaneSecondTenantIsNotStarvedByTheFirst(t *testing.T) {
	busy := newRegistryFixture(t)
	quiet := newRegistryFixture(t)

	RegisterScheduledTask(ScheduledTask{
		Key: "test.fair", Description: "LLM work", DefaultCron: "*/5 * * * *", LLMBound: true, Run: noopRun,
	})
	for i := range 7 {
		RegisterScheduledTask(ScheduledTask{
			Key: fmt.Sprintf("test.fair.busy.%d", i), Description: "LLM work", DefaultCron: "*/5 * * * *",
			LLMBound:  true,
			AppliesTo: func(_ context.Context, id uuid.UUID) bool { return id == busy.tenant.ID },
			Run:       noopRun,
		})
	}
	busy.reconcile(t)
	quiet.reconcile(t)
	busy.backdate(t, 60) // the busy tenant's eight rows are all older
	quiet.backdate(t, 1)

	both := []uuid.UUID{busy.tenant.ID, quiet.tenant.ID}
	count := func(jobs []models.Job) map[uuid.UUID]int {
		n := map[uuid.UUID]int{}
		for _, j := range jobs {
			n[j.TenantID]++
		}
		return n
	}

	// Four slots, cap of three: the quiet tenant's one row is claimed
	// alongside three of the busy tenant's, not after all eight.
	first, err := models.ClaimDueTasksForTenants(busy.ctx, busy.pool, both, models.JobLaneAgent, 4, 3)
	if err != nil {
		t.Fatalf("claiming: %v", err)
	}
	got := count(first)
	if got[quiet.tenant.ID] != 1 || got[busy.tenant.ID] != 3 {
		t.Fatalf("first claim = %d busy, %d quiet; want 3 and 1", got[busy.tenant.ID], got[quiet.tenant.ID])
	}

	// The busy tenant now has three running. More free slots change
	// nothing for it until one of those finishes.
	second, err := models.ClaimDueTasksForTenants(busy.ctx, busy.pool, both, models.JobLaneAgent, 10, 3)
	if err != nil {
		t.Fatalf("claiming again: %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("claimed %d more with the busy tenant at its cap, want 0", len(second))
	}

	// Without a cap the same query is plain oldest-first, as before.
	rest, err := models.ClaimDueTasksForTenants(busy.ctx, busy.pool, both, models.JobLaneAgent, 10, 0)
	if err != nil {
		t.Fatalf("uncapped claim: %v", err)
	}
	if n := count(rest)[busy.tenant.ID]; n != 5 {
		t.Fatalf("uncapped claim took %d of the busy tenant's remaining rows, want 5", n)
	}
}
