package scheduler

// Heartbeats and what a job may still do once its claim looks lost.

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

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
	// bail lets the jobs below go when the test gives up. Without it a
	// failure leaves the first run holding poolA's only connection, and
	// closing the pool then waits for it until the package times out.
	bail := make(chan struct{})
	t.Cleanup(func() { close(bail) })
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
				select {
				case <-release:
				case <-bail:
				}
				return nil
			}
			conn, err := poolA.Acquire(ctx)
			if err != nil {
				return err
			}
			select {
			case <-ctx.Done():
			case <-bail:
				conn.Release()
				return errors.New("the test gave up before this job was told to stop")
			}
			firstTold.Store(time.Now().UnixNano())
			firstCause.Store(context.Cause(ctx))
			conn.Release()
			select {
			case <-firstMayReturn:
			case <-bail:
			}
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
	// is really sent (its context outlives the lost claim, and its pool
	// is free again), so it is the claim fence, and nothing else, that
	// keeps it off the row B owns. The direct call proves the write gets
	// through to the database and is refused there.
	owned := f.row(t, "test.starve")
	if rel, err := models.UpdateJobAfterRun(f.ctx, poolA, f.tenant.ID, owned.ID, ptrUUID(uuid.New()), time.Now().Add(time.Hour), nil); err != nil || rel.Applied {
		t.Fatalf("a completion under a claim that is not the row's = %+v, %v; want sent and not applied", rel, err)
	}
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

func ptrUUID(u uuid.UUID) *uuid.UUID { return &u }

// syncBuffer is a log sink several goroutines may write to.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// captureLogs sends slog to a buffer for the length of a test.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// One scheduler, no rival. Its pool is tied up for longer than a claim
// may go without a heartbeat while a job that does not watch its context
// is mid-flight, so the job is told its claim is lost. Nobody took the
// row: the job must still be able to record that it finished, or the row
// is recovered and the job, and whatever it posted, happens twice.
func TestClaimThoughtLost_FinishedJobStillRecordsCompletionAndRunsOnce(t *testing.T) {
	f := newRegistryFixture(t)
	shortenClocks(t, 100*time.Millisecond, time.Second)

	pool := extraPool(t, 1)
	sched := &Scheduler{pool: pool, recoverTenants: []uuid.UUID{f.tenant.ID}}
	RegisterJobRunner(&builtinRunner{s: sched})
	t.Cleanup(func() { ClearJobRunnerForTest(string(models.JobTypeBuiltin)) })

	var started, effects atomic.Int64
	var causeAtEnd atomic.Value
	RegisterScheduledTask(ScheduledTask{
		Key: "test.thoughtlost", Description: "posts once", DefaultCron: "*/5 * * * *", LLMBound: true,
		Run: func(ctx context.Context, _ models.Job) error {
			if started.Add(1) == 1 {
				conn, err := pool.Acquire(context.Background())
				if err != nil {
					return err
				}
				time.Sleep(1200 * time.Millisecond) // a slow step that cannot be cancelled
				conn.Release()
				if ctx.Err() != nil {
					causeAtEnd.Store(context.Cause(ctx))
				}
			}
			effects.Add(1) // "post to Slack"
			return nil
		},
	})
	f.reconcile(t)
	f.backdate(t, 1)
	tenants := []uuid.UUID{f.tenant.ID}
	lane := agentLane(sched, 6)
	lane.claimAndDispatch(f.ctx, tenants)
	waitFor(t, func() bool { return started.Load() == 1 }, "start")
	lane.drain()

	if cause, _ := causeAtEnd.Load().(error); !errors.Is(cause, ErrClaimLost) {
		t.Fatalf("the job's context ended with %v; this test needs it told its claim is lost", cause)
	}
	row := f.row(t, "test.thoughtlost")
	if row.Status != models.JobStatusActive || row.ClaimToken != nil || !row.NextRunAt.After(time.Now()) {
		t.Fatalf("after the run: status %q token %v next_run_at %v, want its completion recorded",
			row.Status, row.ClaimToken, row.NextRunAt)
	}
	// Recovery and claiming go on as usual; there is nothing to pick up.
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		sched.recoverStuck(f.ctx)
		lane.claimAndDispatch(f.ctx, tenants)
		time.Sleep(20 * time.Millisecond)
	}
	lane.drain()
	if n := effects.Load(); n != 1 {
		t.Errorf("the job's side effect happened %d times, want once", n)
	}
}

// A job that is finishing as the process is told to stop records its
// completion too: left 'running', the row waits for the startup recovery
// and then runs again.
func TestShutdownMidJob_CompletionIsStillRecorded(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterJobRunner(&builtinRunner{s: f.sched})
	t.Cleanup(func() { ClearJobRunnerForTest(string(models.JobTypeBuiltin)) })

	var started atomic.Int64
	finish := make(chan struct{})
	RegisterScheduledTask(ScheduledTask{
		Key: "test.sigterm", Description: "finishes late", DefaultCron: "*/5 * * * *", LLMBound: true,
		Run: func(context.Context, models.Job) error {
			started.Add(1)
			<-finish
			return nil
		},
	})
	f.reconcile(t)
	f.backdate(t, 1)
	ctx, shutdown := context.WithCancel(f.ctx)
	lane := agentLane(f.sched, 1)
	lane.claimAndDispatch(ctx, []uuid.UUID{f.tenant.ID})
	waitFor(t, func() bool { return started.Load() == 1 }, "start")
	shutdown()
	close(finish)
	lane.drain()
	if row := f.row(t, "test.sigterm"); row.Status != models.JobStatusActive || row.ClaimToken != nil || !row.NextRunAt.After(time.Now()) {
		t.Errorf("after shutdown: status %q token %v next_run_at %v, want the completed run recorded",
			row.Status, row.ClaimToken, row.NextRunAt)
	}
}

// A heartbeat that lands after a job has recorded its completion, and
// before the job's goroutine has stopped it, finds the row no longer
// under the claim. That is a job that finished, not a lost claim, and
// must not be logged as an error.
func TestHeartbeatAfterCompletion_IsNotReportedAsALostClaim(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterJobRunner(&builtinRunner{s: f.sched})
	t.Cleanup(func() { ClearJobRunnerForTest(string(models.JobTypeBuiltin)) })
	shortenClocks(t, 20*time.Millisecond, time.Hour)
	logs := captureLogs(t)

	RegisterScheduledTask(ScheduledTask{Key: "test.quiet", Description: "x", DefaultCron: "*/5 * * * *", LLMBound: true, Run: noopRun})
	f.reconcile(t)
	f.backdate(t, 1)
	jobs, err := models.ClaimDueTasksForTenants(f.ctx, f.pool, []uuid.UUID{f.tenant.ID}, models.JobLaneAgent, 1, 0)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim: %d, %v", len(jobs), err)
	}
	lane := agentLane(f.sched, 1)
	var lost atomic.Bool
	stop := lane.heartbeat(f.ctx, &jobs[0], func(error) { lost.Store(true) })
	// The job records its completion, then takes a few beats to return.
	f.sched.ExecuteBuiltinTask(f.ctx, jobs[0])
	time.Sleep(100 * time.Millisecond)
	stop()
	time.Sleep(50 * time.Millisecond)
	if lost.Load() || strings.Contains(logs.String(), "job claim is gone") {
		t.Errorf("a finished job's last heartbeat was treated as a lost claim (lost=%v):\n%s", lost.Load(), logs.String())
	}

	// A job still at work when its row goes is another matter: that is
	// reported, and the job told, once the moment's grace is up.
	orig := claimGoneGrace
	claimGoneGrace = 50 * time.Millisecond
	t.Cleanup(func() { claimGoneGrace = orig })
	stop = lane.heartbeat(f.ctx, &jobs[0], func(error) { lost.Store(true) })
	defer stop()
	waitFor(t, lost.Load, "a job whose row is gone to be told")
	if !strings.Contains(logs.String(), "job claim is gone") {
		t.Errorf("a claim really lost was not reported:\n%s", logs.String())
	}
}
