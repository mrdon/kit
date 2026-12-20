package agents

import (
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
)

// What a deploy does to a run in flight, end to end: the process dies, the
// run and its job stay 'running'. The scheduler hands the abandoned job
// back within minutes; the runner that claims it must end the run (note
// on the task, task blocked, job done), not carry on mid-turn and not
// leave it running for the hourly sweep.
func TestRecoveredJob_EndsTheRunItWasCarryingAsInterrupted(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	tk := w.assign("Write a post", a.UserID)
	run := w.onlyRun()
	if _, err := w.pool.Exec(w.ctx, `UPDATE jobs SET status = 'running', claimed_at = now() - interval '2 hours' WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, *run.JobID); err != nil {
		t.Fatalf("marking job running: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE agent_runs SET status = 'running', started_at = now() WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, run.ID); err != nil {
		t.Fatalf("marking run running: %v", err)
	}
	w.runDue()
	if still, _ := getRun(w.ctx, w.pool, w.tenant.ID, run.ID); still.Status != StatusRunning {
		t.Fatalf("fixture: run = %s before recovery, want it stuck running", still.Status)
	}

	// An hour's cutoff, so other packages' fixtures are left alone.
	if _, err := models.RecoverStuckTasks(w.ctx, w.pool, time.Hour); err != nil {
		t.Fatalf("recover: %v", err)
	}
	w.runDue()

	if n := len(w.llm.calls()); n != 0 {
		t.Errorf("the recovered run called the model %d time(s); picking up mid-turn is not safe", n)
	}
	after, _ := getRun(w.ctx, w.pool, w.tenant.ID, run.ID)
	if after.Status != StatusFailed || !strings.Contains(after.Error, "interrupted") {
		t.Errorf("run = %s / %q, want failed as interrupted", after.Status, after.Error)
	}
	got, events := w.taskNow(tk.ID)
	if got.Status != "blocked" {
		t.Errorf("task = %s, want blocked so someone looks at it", got.Status)
	}
	if c := commentsBy(events, a.UserID); len(c) != 1 || !strings.Contains(c[0], "interrupted") {
		t.Errorf("the task should carry one note saying the run was interrupted, got %q", c)
	}
	job, _ := models.GetJob(w.ctx, w.pool, w.tenant.ID, *run.JobID)
	if job.Status != models.JobStatusCompleted {
		t.Errorf("job = %s, want completed", job.Status)
	}
	// The task is free again: a reply wakes a new run.
	if err := task.Service().AddComment(w.ctx, w.maya, tk.ID, "try again please"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if n := len(w.runs()); n != 2 {
		t.Errorf("runs = %d, want a new one queued now the interrupted run has ended", n)
	}
}

// A run found 'running' when its job is claimed is only "interrupted" if
// the job was handed back from an abandoned claim. Claimed any other way,
// a stretch may still be working it: this one must not fail the run, call
// the model, or touch the task.
func TestClaimOfARunningRunThatWasNotRecoveredLeavesItAlone(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	tk := w.assign("Write a post", a.UserID)
	run := w.onlyRun()
	if _, err := w.pool.Exec(w.ctx, `UPDATE agent_runs SET status = 'running', started_at = now() WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, run.ID); err != nil {
		t.Fatalf("marking run running: %v", err)
	}
	w.runDue()

	if n := len(w.llm.calls()); n != 0 {
		t.Errorf("the second claim called the model %d time(s)", n)
	}
	if after, _ := getRun(w.ctx, w.pool, w.tenant.ID, run.ID); after.Status != StatusRunning || after.Error != "" {
		t.Errorf("run = %s / %q, want left running for the stretch that has it", after.Status, after.Error)
	}
	got, events := w.taskNow(tk.ID)
	if got.Status == "blocked" || len(commentsBy(events, a.UserID)) != 0 {
		t.Errorf("task = %s with agent notes %q, want untouched", got.Status, commentsBy(events, a.UserID))
	}
	// If nobody is behind it after all, the sweep still ends it.
	if _, err := w.pool.Exec(w.ctx, `UPDATE agent_runs SET started_at = now() - interval '2 hours', created_at = now() - interval '2 hours' WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, run.ID); err != nil {
		t.Fatalf("ageing the run: %v", err)
	}
	if n, err := w.svc.FailStuckRuns(w.ctx, w.tenant.ID, StuckRunAfter); err != nil || n != 1 {
		t.Fatalf("FailStuckRuns = %d, %v; want the abandoned run", n, err)
	}
}
