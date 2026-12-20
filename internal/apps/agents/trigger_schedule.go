package agents

// The jobs row behind a schedule trigger binding. Firing it calls no
// model: for each scheduled instant that has come due it opens the
// binding's task for that period, through the same Open every trigger
// kind gets, so the kind's dedup key (the period) is what keeps a re-fire
// or a catch-up from making a second task.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/agents/schedkind"
	"github.com/mrdon/kit/internal/models"
)

// maxCatchUp bounds how many missed instants one run makes up. A schedule
// that was down longer than that (a daily cron, a year) makes up the
// latest ones and skips the earlier.
const maxCatchUp = 62

// scheduleNow is the clock a firing reads. A variable so a test about one
// calendar date can stand still on it.
var scheduleNow = time.Now

// retryAfter is how soon a schedule whose firing failed is tried again;
// refusedRetryAfter, one the binding's agent could not take.
var (
	retryAfter        = 5 * time.Minute
	refusedRetryAfter = time.Hour
)

// scheduleRunner is the scheduler.JobRunner for job_type trigger_schedule.
type scheduleRunner struct{ app *AgentsApp }

func (r *scheduleRunner) JobType() string { return string(models.JobTypeTriggerSchedule) }

// fireResult is how one run of a schedule job went.
type fireResult struct {
	next   time.Time  // when to run next, on success
	resume *time.Time // the instant a failed or refused firing stopped at
	retire string     // non-empty: nothing left to do, and why
	err    error
}

// Run fires a binding's schedule for every instant that is due (more than
// one after downtime) and sets the next fire. A binding that is gone or
// switched off retires the job. A firing that fails or is refused keeps
// its instant, so the retry names the same period.
func (r *scheduleRunner) Run(ctx context.Context, job *models.Job) error {
	s := r.app.svc
	rctx, cancel := detached(ctx)
	defer cancel()
	res := s.fireDue(ctx, job)
	if res.retire != "" {
		if _, err := models.ParkJob(rctx, s.pool, job.TenantID, job.ID, job.ClaimToken, res.retire); err != nil {
			slog.Error("parking schedule job", "job_id", job.ID, "error", err)
		}
		return nil
	}
	var lastErr *string
	next := res.next
	if res.err != nil {
		msg := res.err.Error()
		lastErr = &msg
		next = scheduleNow().Add(retryAfter)
		var refused *refusedError
		if errors.As(res.err, &refused) {
			next = scheduleNow().Add(refusedRetryAfter)
		} else {
			slog.Error("schedule trigger failed", "job_id", job.ID, "tenant_id", job.TenantID, "error", res.err)
		}
	}
	if err := models.SetTriggerScheduleResume(rctx, s.pool, job.TenantID, job.ID, res.resume); err != nil {
		slog.Error("recording where a schedule resumes", "job_id", job.ID, "error", err)
	}
	if _, err := models.UpdateJobAfterRun(rctx, s.pool, job.TenantID, job.ID, job.ClaimToken, next, lastErr); err != nil {
		slog.Error("rescheduling schedule job", "job_id", job.ID, "error", err)
	}
	return nil
}

// dueInstants lists the cron instants from start up to now, the latest
// maxCatchUp of them if more are due, and the first instant after now.
func dueInstants(cronExpr, tz string, start, now time.Time) (due []time.Time, next time.Time, err error) {
	at := start
	for n := 0; !at.After(now) && n < 1_000_000; n++ {
		due = append(due, at)
		if len(due) > maxCatchUp {
			due = due[1:]
		}
		if at, err = models.NextCronRun(cronExpr, tz, at); err != nil {
			return nil, time.Time{}, err
		}
	}
	return due, at, nil
}

// fireDue fires each scheduled instant that is due, from where the job
// resumes (or its due time) up to now, stopping at the first that fails.
func (s *AgentService) fireDue(ctx context.Context, job *models.Job) fireResult {
	cfg, berr := job.TriggerScheduleConfigOf()
	if berr != nil {
		return fireResult{retire: berr.Error()}
	}
	b, berr := getBinding(ctx, s.pool, job.TenantID, cfg.BindingID)
	if berr != nil {
		return fireResult{err: berr}
	}
	kind, known := agenthooks.TriggerKindByName(schedkind.KindName)
	switch {
	case b == nil:
		return fireResult{retire: "its trigger binding was deleted"}
	case !b.Enabled:
		return fireResult{retire: "its trigger binding is switched off"}
	case !known || b.Kind != schedkind.KindName:
		return fireResult{retire: "it is not a schedule binding"}
	}
	tenant, berr := models.GetTenantByID(ctx, s.pool, job.TenantID)
	if berr != nil || tenant == nil {
		return fireResult{err: errors.Join(errors.New("loading the workspace"), berr)}
	}
	// The workspace's timezone as it is now, not as the job was made.
	tz := tenant.Timezone
	loc, lerr := time.LoadLocation(tz)
	if lerr != nil {
		return fireResult{retire: "bad timezone: " + lerr.Error()}
	}
	start := job.NextRunAt
	if cfg.ResumeAt != nil {
		start = *cfg.ResumeAt
	}
	due, next, cerr := dueInstants(job.CronExpr, tz, start, scheduleNow())
	if cerr != nil {
		return fireResult{retire: "cannot schedule the next run: " + cerr.Error()}
	}
	for _, at := range due {
		if err := s.fireBinding(ctx, kind, b, at.In(loc)); err != nil {
			failed := at
			return fireResult{resume: &failed, err: fmt.Errorf("firing %s: %w", at.In(loc).Format("2006-01-02 15:04"), err)}
		}
	}
	return fireResult{next: next}
}
