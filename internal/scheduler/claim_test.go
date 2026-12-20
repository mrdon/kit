package scheduler

// Claims under pressure: many claimers at once, two schedulers on one
// database, a heartbeat that cannot get through, a decision answered
// while its job is still running, and the first minutes after a deploy.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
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

// A's pool is exhausted while its job runs (a pool of one, held by the
// job itself), so its heartbeat cannot get through. A cannot know whether
// B has taken the row, so it must tell its job to stop before B is
// allowed to, and whatever A's job writes afterwards must not land on the
// row B now owns.
func TestHeartbeatStarved_JobIsToldToStopAndCannotOverwriteTheNewClaim(t *testing.T) {
	f := newRegistryFixture(t)
	// A gives up its claim two beats short of the stale cutoff; beats this
	// long keep that margin clear of scheduling noise.
	shortenClocks(t, 100*time.Millisecond, time.Second)

	poolA := extraPool(t, 1)
	schedA := &Scheduler{pool: poolA}
	RegisterJobRunner(&builtinRunner{s: schedA})
	t.Cleanup(func() { ClearJobRunnerForTest(string(models.JobTypeBuiltin)) })

	var (
		started     atomic.Int64
		firstCause  atomic.Value // error
		firstTold   atomic.Int64 // unix nanos when the first run's ctx ended
		secondStart atomic.Int64 // unix nanos when the second run started
	)
	firstMayReturn := make(chan struct{})
	release := make(chan struct{})
	RegisterScheduledTask(ScheduledTask{
		Key: "test.starve", Description: "holds the pool", DefaultCron: "*/5 * * * *", LLMBound: true,
		Run: func(ctx context.Context, _ models.Job) error {
			if started.Add(1) > 1 {
				secondStart.Store(time.Now().UnixNano())
				<-release
				return nil
			}
			conn, err := poolA.Acquire(ctx)
			if err != nil {
				return err
			}
			<-ctx.Done()
			firstTold.Store(time.Now().UnixNano())
			firstCause.Store(context.Cause(ctx))
			conn.Release()
			<-firstMayReturn
			return nil
		},
	})
	f.reconcile(t)
	f.backdate(t, 1)
	tenants := []uuid.UUID{f.tenant.ID}

	laneA := agentLane(schedA, 6)
	laneA.claimAndDispatch(f.ctx, tenants)
	waitFor(t, func() bool { return started.Load() == 1 }, "start")

	schedB := f.otherScheduler(f.pool)
	laneB := agentLane(schedB, 6)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && started.Load() < 2 {
		schedB.recoverStuck(f.ctx)
		laneB.claimAndDispatch(f.ctx, tenants)
		time.Sleep(10 * time.Millisecond)
	}
	if started.Load() != 2 {
		t.Fatal("B never took the job A could not heartbeat")
	}
	waitFor(t, func() bool { return firstTold.Load() != 0 }, "A's job to be told its claim is lost")
	if cause, _ := firstCause.Load().(error); !errors.Is(cause, ErrClaimLost) {
		t.Errorf("A's job context ended with cause %v, want ErrClaimLost", cause)
	}
	if told, second := firstTold.Load(), secondStart.Load(); told > second {
		t.Errorf("A's job was told to stop %v after B started the same job; it must be told first",
			time.Duration(told-second))
	}

	// A's job returns now, while B is running the row. A's post-run write
	// must not touch it.
	owned := f.row(t, "test.starve")
	close(firstMayReturn)
	laneA.drain()
	after := f.row(t, "test.starve")
	if after.Status != models.JobStatusRunning || after.ClaimToken == nil || owned.ClaimToken == nil ||
		*after.ClaimToken != *owned.ClaimToken || !after.NextRunAt.Equal(owned.NextRunAt) {
		t.Errorf("A's late completion changed the row B owns: status %q, token %v (was %v), next_run_at %v (was %v)",
			after.Status, after.ClaimToken, owned.ClaimToken, after.NextRunAt, owned.NextRunAt)
	}
	close(release)
	laneB.drain()
	if done := f.row(t, "test.starve"); done.Status != models.JobStatusActive || !done.NextRunAt.After(time.Now()) {
		t.Errorf("after B finished: status %q next_run_at %v, want active with a future run", done.Status, done.NextRunAt)
	}
}

// The moment a row stops being running under a job's claim, that job's
// context ends: a healthy heartbeat that touches no row is a lost claim.
func TestHeartbeat_ZeroRowsEndsTheJob(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterJobRunner(&builtinRunner{s: f.sched})
	t.Cleanup(func() { ClearJobRunnerForTest(string(models.JobTypeBuiltin)) })
	shortenClocks(t, 20*time.Millisecond, time.Hour)

	var started atomic.Int64
	cause := make(chan error, 1)
	RegisterScheduledTask(ScheduledTask{
		Key: "test.lost", Description: "waits", DefaultCron: "*/5 * * * *", LLMBound: true,
		Run: func(ctx context.Context, _ models.Job) error {
			started.Add(1)
			select {
			case <-ctx.Done():
				cause <- context.Cause(ctx)
			case <-time.After(5 * time.Second):
				cause <- nil
			}
			return nil
		},
	})
	f.reconcile(t)
	f.backdate(t, 1)
	lane := agentLane(f.sched, 1)
	lane.claimAndDispatch(f.ctx, []uuid.UUID{f.tenant.ID})
	waitFor(t, func() bool { return started.Load() == 1 }, "start")
	// Someone else takes the row: a new token on it.
	other := uuid.New()
	if _, err := f.pool.Exec(f.ctx, `UPDATE jobs SET claim_token = $2 WHERE tenant_id = $1 AND builtin_key = 'test.lost'`,
		f.tenant.ID, other); err != nil {
		t.Fatal(err)
	}
	if got := <-cause; !errors.Is(got, ErrClaimLost) {
		t.Fatalf("job context cause = %v, want ErrClaimLost within a heartbeat", got)
	}
	lane.drain()
	if row := f.row(t, "test.lost"); row.Status != models.JobStatusRunning || row.ClaimToken == nil || *row.ClaimToken != other {
		t.Errorf("the job that lost its claim wrote to the row: status %q token %v", row.Status, row.ClaimToken)
	}
}

// Post-run writes are fenced on the claim. A run whose row was recovered
// and re-claimed reports Applied=false and changes nothing.
func TestCompletionWritesAreFencedOnTheClaim(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterScheduledTask(ScheduledTask{Key: "test.fence", Description: "x", DefaultCron: "*/5 * * * *", Run: noopRun})
	f.reconcile(t)
	f.backdate(t, 1)
	tenants := []uuid.UUID{f.tenant.ID}
	claim := func() models.Job {
		t.Helper()
		jobs, err := models.ClaimDueTasksForTenants(f.ctx, f.pool, tenants, models.JobLaneFunction, 1, 0)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim = %d jobs, err %v", len(jobs), err)
		}
		if jobs[0].ClaimToken == nil {
			t.Fatal("a claim carries no token")
		}
		return jobs[0]
	}
	first := claim()
	if _, err := f.pool.Exec(f.ctx, `UPDATE jobs SET claimed_at = now() - interval '2 hours' WHERE id = $1`, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := models.RecoverStuckTasksForTenants(f.ctx, f.pool, tenants, time.Hour); err != nil {
		t.Fatal(err)
	}
	if held, err := models.HeartbeatJob(f.ctx, f.pool, first.TenantID, first.ID, first.ClaimToken); err != nil || held {
		t.Errorf("heartbeat on a recovered claim = %v, %v; want false", held, err)
	}
	second := claim()
	if second.RecoveredAt == nil {
		t.Error("a claim that follows a recovery should say so (RecoveredAt)")
	}
	if *second.ClaimToken == *first.ClaimToken {
		t.Fatal("the second claim reused the first claim's token")
	}

	next := time.Now().Add(time.Hour)
	msg := "late"
	for name, write := range map[string]func() (models.JobRelease, error){
		"UpdateJobAfterRun": func() (models.JobRelease, error) {
			return models.UpdateJobAfterRun(f.ctx, f.pool, first.TenantID, first.ID, first.ClaimToken, next, &msg)
		},
		"CompleteTask": func() (models.JobRelease, error) {
			return models.CompleteTask(f.ctx, f.pool, first.TenantID, first.ID, first.ClaimToken, &msg)
		},
		"ReleaseAgentTaskJob": func() (models.JobRelease, error) {
			return models.ReleaseAgentTaskJob(f.ctx, f.pool, first.TenantID, first.ID, first.ClaimToken, &msg)
		},
		"ParkJob": func() (models.JobRelease, error) {
			return models.ParkJob(f.ctx, f.pool, first.TenantID, first.ID, first.ClaimToken, msg)
		},
	} {
		rel, err := write()
		if err != nil || rel.Applied {
			t.Errorf("%s under a lost claim = %+v, %v; want not applied", name, rel, err)
		}
	}
	if err := models.UnclaimJob(f.ctx, f.pool, first.TenantID, first.ID, first.ClaimToken); err != nil {
		t.Fatal(err)
	}
	row := f.row(t, "test.fence")
	if row.Status != models.JobStatusRunning || *row.ClaimToken != *second.ClaimToken || row.LastError != nil {
		t.Fatalf("a lost claim's writes reached the row: %+v", row)
	}
	// The claim that owns the row completes it.
	if held, err := models.HeartbeatJob(f.ctx, f.pool, second.TenantID, second.ID, second.ClaimToken); err != nil || !held {
		t.Errorf("heartbeat on the live claim = %v, %v; want true", held, err)
	}
	rel, err := models.UpdateJobAfterRun(f.ctx, f.pool, second.TenantID, second.ID, second.ClaimToken, next, nil)
	if err != nil || !rel.Applied || rel.Requeued {
		t.Fatalf("the owner's completion = %+v, %v", rel, err)
	}
	row = f.row(t, "test.fence")
	if row.Status != models.JobStatusActive || row.ClaimedAt != nil || row.ClaimToken != nil || row.RecoveredAt != nil {
		t.Errorf("after completion: status %q claimed_at %v token %v recovered_at %v, want active with the claim cleared",
			row.Status, row.ClaimedAt, row.ClaimToken, row.RecoveredAt)
	}
}

// A decision resolved while its origin job is still running must not put
// the row back in the queue under its runner: with a lane wider than one
// the same job then ran twice at once. The resume is recorded and the
// finishing runner requeues the job, which then runs once more.
func TestRequeueWhileRunning_WaitsForTheRunnerThenRunsAgain(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterJobRunner(&builtinRunner{s: f.sched})
	t.Cleanup(func() { ClearJobRunnerForTest(string(models.JobTypeBuiltin)) })

	release := make(chan struct{})
	started := registerSlowAgentJobs("test.requeue", 1, release)
	f.reconcile(t)
	tenants := []uuid.UUID{f.tenant.ID}
	row := f.row(t, "test.requeue.0")

	u, err := models.GetOrCreateUser(f.ctx, f.pool, f.tenant.ID, "U_"+uuid.NewString()[:8], "x", "")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := models.CreateAgentSession(f.ctx, f.pool, f.tenant.ID, "C1", "job-x", u.ID, "x")
	if err != nil {
		t.Fatal(err)
	}
	requeue := func() {
		t.Helper()
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := models.RequeueJobForResumeTx(f.ctx, tx, f.tenant.ID, row.ID, sess.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
	}

	for _, width := range []int{1, 6} {
		started.Store(0)
		if _, err := f.pool.Exec(f.ctx, `
			UPDATE jobs SET status='active', next_run_at = now() - interval '1 minute', claimed_at = NULL,
				claim_token = NULL, resume_session_id = NULL, requeue_pending = false
			WHERE id=$1`, row.ID); err != nil {
			t.Fatal(err)
		}
		lane := agentLane(f.sched, width)
		lane.claimAndDispatch(f.ctx, tenants)
		waitFor(t, func() bool { return started.Load() == 1 }, "start")

		requeue()
		lane.claimAndDispatch(f.ctx, tenants)
		time.Sleep(150 * time.Millisecond)
		if n := started.Load(); n != 1 {
			t.Fatalf("lane width %d: the same job is running %d times at once", width, n)
		}
		mid := f.row(t, "test.requeue.0")
		if mid.Status != models.JobStatusRunning || mid.ResumeSessionID == nil || *mid.ResumeSessionID != sess.ID {
			t.Fatalf("lane width %d: mid-run row = status %q resume %v, want still running with the resume recorded",
				width, mid.Status, mid.ResumeSessionID)
		}

		release <- struct{}{}
		lane.drain()
		after := f.row(t, "test.requeue.0")
		if after.Status != models.JobStatusActive || after.NextRunAt.After(time.Now()) {
			t.Fatalf("lane width %d: after the runner finished: status %q next_run_at %v, want due now",
				width, after.Status, after.NextRunAt)
		}
		// And it runs again, once.
		lane.claimAndDispatch(f.ctx, tenants)
		waitFor(t, func() bool { return started.Load() == 2 }, "the resumed run")
		release <- struct{}{}
		lane.drain()
		if final := f.row(t, "test.requeue.0"); final.Status != models.JobStatusActive || !final.NextRunAt.After(time.Now()) {
			t.Errorf("lane width %d: after the resumed run: status %q next_run_at %v, want back on its cron",
				width, final.Status, final.NextRunAt)
		}
	}

	// The agents app's release does the same: a stretch that ends after
	// its approval card was answered requeues its job rather than
	// completing it, and one whose card is still open completes it.
	for _, answered := range []bool{true, false} {
		if _, err := f.pool.Exec(f.ctx, `
			UPDATE jobs SET status='active', next_run_at = now() - interval '1 minute', requeue_pending = false
			WHERE id=$1`, row.ID); err != nil {
			t.Fatal(err)
		}
		jobs, err := models.ClaimDueTasksForTenants(f.ctx, f.pool, tenants, models.JobLaneAgent, 1, 0)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim: %d, %v", len(jobs), err)
		}
		if answered {
			requeue()
		}
		rel, err := models.ReleaseAgentTaskJob(f.ctx, f.pool, f.tenant.ID, row.ID, jobs[0].ClaimToken, nil)
		if err != nil || !rel.Applied || rel.Requeued != answered {
			t.Fatalf("release (card answered mid-run: %v) = %+v, %v", answered, rel, err)
		}
		want := models.JobStatusCompleted
		if answered {
			want = models.JobStatusActive
		}
		if got := f.row(t, "test.requeue.0"); got.Status != want {
			t.Errorf("after release (card answered mid-run: %v) the job is %q, want %q", answered, got.Status, want)
		}
	}

	// A row that is not running is requeued at once, as before.
	if _, err := f.pool.Exec(f.ctx, `UPDATE jobs SET status='completed', next_run_at = now() + interval '1 hour' WHERE id=$1`, row.ID); err != nil {
		t.Fatal(err)
	}
	requeue()
	if idle := f.row(t, "test.requeue.0"); idle.Status != models.JobStatusActive || idle.NextRunAt.After(time.Now()) {
		t.Errorf("requeue of an idle row: status %q next_run_at %v, want active and due", idle.Status, idle.NextRunAt)
	}
}

// The process a deploy replaces never heartbeats. For the first fifteen
// minutes after start, a job it has been running for six is not taken for
// abandoned; after that the heartbeat-era cutoff applies.
func TestRecoverStuck_UsesTheOldCutoffJustAfterStart(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterScheduledTask(ScheduledTask{Key: "test.deploy", Description: "x", DefaultCron: "*/5 * * * *", Run: noopRun})
	f.reconcile(t)
	f.backdate(t, 1)
	tenants := []uuid.UUID{f.tenant.ID}
	if jobs, err := models.ClaimDueTasksForTenants(f.ctx, f.pool, tenants, models.JobLaneFunction, 1, 0); err != nil || len(jobs) != 1 {
		t.Fatalf("claim: %d, %v", len(jobs), err)
	}
	// Claimed six minutes ago and never refreshed, as the old process leaves it.
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE jobs SET claimed_at = now() - interval '6 minutes', claim_token = NULL
		WHERE tenant_id = $1 AND builtin_key = 'test.deploy'`, f.tenant.ID); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	clock := started
	s := &Scheduler{pool: f.pool, recoverTenants: tenants, startedAt: started, now: func() time.Time { return clock }}
	status := func() models.JobStatus { return f.row(t, "test.deploy").Status }

	for _, since := range []time.Duration{0, time.Minute, 14*time.Minute + 59*time.Second} {
		clock = started.Add(since)
		if got := s.staleCutoff(); got != legacyStaleAfter {
			t.Errorf("%v after start the cutoff is %v, want the pre-heartbeat %v", since, got, legacyStaleAfter)
		}
		s.recoverStuck(f.ctx)
		if status() != models.JobStatusRunning {
			t.Fatalf("%v after start, a job the old process may still be running was recovered", since)
		}
	}
	clock = started.Add(legacyGrace)
	if got := s.staleCutoff(); got != models.JobStaleAfter {
		t.Errorf("after the grace the cutoff is %v, want %v", got, models.JobStaleAfter)
	}
	s.recoverStuck(f.ctx)
	if status() != models.JobStatusActive {
		t.Errorf("after the grace a claim six minutes stale should be recovered, status %q", status())
	}
	// Within the grace a claim older than the old cutoff is still recovered.
	if _, err := f.pool.Exec(f.ctx, `
		UPDATE jobs SET status = 'running', claimed_at = now() - interval '16 minutes'
		WHERE tenant_id = $1 AND builtin_key = 'test.deploy'`, f.tenant.ID); err != nil {
		t.Fatal(err)
	}
	clock = started
	s.recoverStuck(f.ctx)
	if status() != models.JobStatusActive {
		t.Errorf("a claim sixteen minutes stale should be recovered even just after start, status %q", status())
	}
}

// A job whose cron no longer parses is parked with the reason, not left
// 'running' to be recovered and re-run every few minutes.
func TestBrokenCronParksTheJobWithLastError(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterScheduledTask(ScheduledTask{Key: "test.cron", Description: "x", DefaultCron: "*/5 * * * *", Run: noopRun})
	f.reconcile(t)
	f.backdate(t, 1)
	jobs, err := models.ClaimDueTasksForTenants(f.ctx, f.pool, []uuid.UUID{f.tenant.ID}, models.JobLaneFunction, 1, 0)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim: %d, %v", len(jobs), err)
	}
	job := jobs[0]
	job.CronExpr = "not a cron"
	f.sched.finishAgentJob(f.ctx, job, nil)
	row := f.row(t, "test.cron")
	if row.Status != models.JobStatusInactive || row.LastError == nil || row.ClaimedAt != nil || row.ClaimToken != nil {
		t.Fatalf("row after a broken cron = status %q last_error %v claimed_at %v, want inactive with the reason",
			row.Status, row.LastError, row.ClaimedAt)
	}
}

// Handing back a claim nobody could run clears the claim with the status.
func TestUnclaimClearsTheClaim(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterScheduledTask(ScheduledTask{Key: "test.unclaim", Description: "x", DefaultCron: "*/5 * * * *", Run: noopRun})
	f.reconcile(t)
	f.backdate(t, 1)
	jobs, err := models.ClaimDueTasksForTenants(f.ctx, f.pool, []uuid.UUID{f.tenant.ID}, models.JobLaneFunction, 1, 0)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim: %d, %v", len(jobs), err)
	}
	f.sched.returnClaimedTaskToActive(f.ctx, jobs[0])
	row := f.row(t, "test.unclaim")
	if row.Status != models.JobStatusActive || row.ClaimedAt != nil || row.ClaimToken != nil {
		t.Errorf("un-claimed row = status %q claimed_at %v token %v, want active with no claim", row.Status, row.ClaimedAt, row.ClaimToken)
	}
}
