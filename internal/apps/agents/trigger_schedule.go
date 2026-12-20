package agents

// The jobs row behind a schedule trigger binding. Firing it calls no
// model: for each scheduled instant that has come due it opens the
// binding's task for that period, through the same Open every trigger
// kind gets, so the kind's dedup key (the period) is what keeps a re-fire
// or a catch-up from making a second task.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/agents/schedkind"
	"github.com/mrdon/kit/internal/models"
)

// maxCatchUp bounds how many missed instants one run makes up. A schedule
// that was down longer than that (a daily cron, a year) makes up the
// earliest ones and skips the rest.
const maxCatchUp = 62

// scheduleNow is the clock a firing reads. A variable so a test about one
// calendar date can stand still on it.
var scheduleNow = time.Now

// retryAfter is how soon a schedule whose firing failed is tried again.
var retryAfter = 5 * time.Minute

// scheduleRunner is the scheduler.JobRunner for job_type trigger_schedule.
type scheduleRunner struct{ app *AgentsApp }

func (r *scheduleRunner) JobType() string { return string(models.JobTypeTriggerSchedule) }

// Run fires a binding's schedule for every instant that is due (more than
// one after downtime) and sets the next fire. A binding that is gone or
// switched off retires the job.
func (r *scheduleRunner) Run(ctx context.Context, job *models.Job) error {
	s := r.app.svc
	rctx, cancel := detached(ctx)
	defer cancel()
	next, retire, fireErr := s.fireDue(ctx, job)
	if retire != "" {
		if _, err := models.ParkJob(rctx, s.pool, job.TenantID, job.ID, job.ClaimToken, retire); err != nil {
			slog.Error("parking schedule job", "job_id", job.ID, "error", err)
		}
		return nil
	}
	var lastErr *string
	if fireErr != nil {
		slog.Error("schedule trigger failed", "job_id", job.ID, "tenant_id", job.TenantID, "error", fireErr)
		msg := fireErr.Error()
		lastErr = &msg
		next = time.Now().Add(retryAfter)
	}
	if _, err := models.UpdateJobAfterRun(rctx, s.pool, job.TenantID, job.ID, job.ClaimToken, next, lastErr); err != nil {
		slog.Error("rescheduling schedule job", "job_id", job.ID, "error", err)
	}
	return nil
}

// fireDue fires each scheduled instant from the job's due time up to now,
// stopping at the first failure. It returns the next instant to run at;
// retire is non-empty when the job has nothing left to do and why.
func (s *AgentService) fireDue(ctx context.Context, job *models.Job) (next time.Time, retire string, err error) {
	bindingID, berr := job.TriggerScheduleBinding()
	if berr != nil {
		return next, berr.Error(), nil
	}
	b, berr := getBinding(ctx, s.pool, job.TenantID, bindingID)
	if berr != nil {
		return next, "", berr
	}
	kind, known := agenthooks.TriggerKindByName(schedkind.KindName)
	switch {
	case b == nil:
		return next, "its trigger binding was deleted", nil
	case !b.Enabled:
		return next, "its trigger binding is switched off", nil
	case !known || b.Kind != schedkind.KindName:
		return next, "it is not a schedule binding", nil
	}
	loc, lerr := time.LoadLocation(job.Timezone)
	if lerr != nil {
		return next, "bad timezone: " + lerr.Error(), nil
	}
	now := scheduleNow()
	at := job.NextRunAt
	for n := 0; !at.After(now) && n < maxCatchUp; n++ {
		if err := s.fireBinding(ctx, kind, b, at.In(loc)); err != nil {
			return next, "", fmt.Errorf("firing %s: %w", at.In(loc).Format("2006-01-02 15:04"), err)
		}
		var cerr error
		if at, cerr = models.NextCronRun(job.CronExpr, job.Timezone, at); cerr != nil {
			return next, "cannot schedule the next run: " + cerr.Error(), nil
		}
	}
	if !at.After(now) { // down for longer than maxCatchUp fires: skip the rest
		var cerr error
		if at, cerr = models.NextCronRun(job.CronExpr, job.Timezone, now); cerr != nil {
			return next, "cannot schedule the next run: " + cerr.Error(), nil
		}
	}
	return at, "", nil
}
