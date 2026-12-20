package scheduler

// What a run's end writes to its row: fenced on the claim, requeued when a
// decision was answered meanwhile, parked when it cannot be rescheduled.

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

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
	if err := models.UnclaimJob(f.ctx, f.pool, first.TenantID, first.ID, first.ClaimToken, nil); err != nil {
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
	sess := f.session(t, u.ID)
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

// session creates a session the fixture's tenant can be deleted with: the
// row goes first, or the tenant's delete fails on it and the tenant leaks.
func (f *registryFixture) session(t *testing.T, userID uuid.UUID) *models.Session {
	t.Helper()
	sess, err := models.CreateAgentSession(f.ctx, f.pool, f.tenant.ID, "C1", "job-"+uuid.NewString()[:8], userID, "x")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.pool.Exec(f.ctx, `UPDATE jobs SET resume_session_id = NULL WHERE tenant_id = $1`, f.tenant.ID); err != nil {
			t.Errorf("clearing resume markers: %v", err)
		}
		if _, err := f.pool.Exec(f.ctx, `DELETE FROM sessions WHERE tenant_id = $1 AND id = $2`, f.tenant.ID, sess.ID); err != nil {
			t.Errorf("deleting session: %v", err)
		}
	})
	return sess
}

// The claim takes the resume marker off the row as it reads it. A second
// card answered a moment later, in the same session, sets the marker
// again with requeue_pending. When the marker was cleared by a later
// statement that compared session ids, that second answer was wiped and
// the job was requeued with no session to resume: a run from scratch.
func TestClaim_TakesTheResumeMarkerSoASecondAnswerInTheSameSessionIsKept(t *testing.T) {
	f := newRegistryFixture(t)
	RegisterScheduledTask(ScheduledTask{Key: "test.resume", Description: "x", DefaultCron: "*/5 * * * *", Run: noopRun})
	f.reconcile(t)
	f.backdate(t, 1)
	tenants := []uuid.UUID{f.tenant.ID}
	row := f.row(t, "test.resume")
	u, err := models.GetOrCreateUser(f.ctx, f.pool, f.tenant.ID, "U_"+uuid.NewString()[:8], "x", "")
	if err != nil {
		t.Fatal(err)
	}
	sess := f.session(t, u.ID)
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
	requeue() // card one, answered while the job was idle
	jobs, err := models.ClaimDueTasksForTenants(f.ctx, f.pool, tenants, models.JobLaneFunction, 1, 0)
	if err != nil || len(jobs) != 1 || jobs[0].ResumeSessionID == nil || *jobs[0].ResumeSessionID != sess.ID {
		t.Fatalf("claim: %+v, %v; want the runner handed the session to resume", jobs, err)
	}
	if mid := f.row(t, "test.resume"); mid.ResumeSessionID != nil {
		t.Fatalf("after the claim the row still carries the marker: %v", mid.ResumeSessionID)
	}
	requeue() // card two of the same session, answered just after the claim
	rel, err := models.CompleteTask(f.ctx, f.pool, f.tenant.ID, row.ID, jobs[0].ClaimToken, nil)
	after := f.row(t, "test.resume")
	if err != nil || !rel.Applied || !rel.Requeued || after.Status != models.JobStatusActive ||
		after.ResumeSessionID == nil || *after.ResumeSessionID != sess.ID {
		t.Fatalf("after the run: release %+v err %v status %q resume %v; want requeued into the same session",
			rel, err, after.Status, after.ResumeSessionID)
	}
	// And the next claim resumes it, once.
	jobs, err = models.ClaimDueTasksForTenants(f.ctx, f.pool, tenants, models.JobLaneFunction, 1, 0)
	if err != nil || len(jobs) != 1 || jobs[0].ResumeSessionID == nil || *jobs[0].ResumeSessionID != sess.ID {
		t.Fatalf("second claim: %+v, %v", jobs, err)
	}
	// A job nothing can run goes back with the marker it was claimed with.
	if err := models.UnclaimJob(f.ctx, f.pool, f.tenant.ID, row.ID, jobs[0].ClaimToken, jobs[0].ResumeSessionID); err != nil {
		t.Fatal(err)
	}
	if back := f.row(t, "test.resume"); back.Status != models.JobStatusActive || back.ResumeSessionID == nil || *back.ResumeSessionID != sess.ID {
		t.Errorf("handed back: status %q resume %v, want active with its marker", back.Status, back.ResumeSessionID)
	}
}
