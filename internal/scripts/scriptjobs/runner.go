// Package scriptjobs runs scheduled library scripts: jobs of type
// "script" in the scheduler's function lane (docs/agent-sandbox.md,
// section 5). A run is the script's approved version in a sandbox with
// the job's stored arguments. No model is called. The output goes to
// one place the job names: a decision card, a Slack post, a task or a
// memory, through the same services, with the same permission checks,
// as if the job's owner had done it by hand.
package scriptjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
	"github.com/mrdon/kit/internal/scripts"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
)

// AlertAfter is how many runs in a row must fail before the job's owner
// is told. They are told once, and not again until a run succeeds.
const AlertAfter = 3

// Alerter tells a job's owner something, out of band. The scheduler's
// own job-failure DM path implements it.
type Alerter interface {
	NotifyJobOwner(ctx context.Context, job models.Job, text string) error
}

// Deps is what the runner needs from the rest of Kit.
type Deps struct {
	Pool  *pgxpool.Pool
	Svc   *services.Services
	Cards *cards.CardService
	// SlackFor returns the tenant's Slack client, for output routed to a
	// channel.
	SlackFor func(ctx context.Context, tenant *models.Tenant) (*kitslack.Client, error)
	Alerter  Alerter
}

// Register installs the runner for script jobs. Call once at startup.
func Register(d Deps) { scheduler.RegisterJobRunner(&runner{d: d}) }

type runner struct{ d Deps }

func (r *runner) JobType() string { return string(models.JobTypeScript) }

// DeferFor is how long a job waits when its workspace already has as many
// script runs in flight as it may.
const DeferFor = 30 * time.Second

// result is how one attempt at a script job ended.
type result struct {
	// failure is empty on success.
	failure string
	// retired: the script is gone and the job should stop.
	retired bool
	// deferred: nothing ran because the workspace was at its cap of
	// script runs. The job is not at fault and runs again shortly.
	deferred bool
}

// Run executes one script job and records how it went. A failure is the
// job's last_error and a count toward the alert, never a retry loop: the
// next run is the next time the schedule says. A job that could not
// start because the workspace's scripts were busy is put back to run in
// a moment, which is neither a run nor a failure: without that, two
// workspaces with slow scripts could hold every slot of the scheduler's
// function lane (see scripts.MaxScheduledRuns).
func (r *runner) Run(ctx context.Context, job *models.Job) error {
	res := r.runOnce(ctx, job)
	// Detached: the outcome is recorded even if the scheduler is stopping.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	switch {
	case res.deferred:
		if err := r.d.Svc.Scripts.DeferJob(dctx, job.TenantID, job.ID, job.ClaimToken, DeferFor); err != nil {
			slog.Error("deferring script job", "job_id", job.ID, "error", err)
		}
		return nil
	case res.retired:
		if err := r.d.Svc.Scripts.PauseJob(dctx, job.TenantID, job.ID, job.ClaimToken, res.failure); err != nil {
			slog.Error("pausing script job", "job_id", job.ID, "error", err)
		}
		return nil
	}
	r.finish(dctx, job, res.failure)
	r.alert(dctx, job, res.failure)
	if res.failure != "" {
		slog.Warn("script job failed", "job_id", job.ID, "tenant_id", job.TenantID, "error", res.failure)
	}
	return nil
}

// runOnce runs the script and delivers its output.
func (r *runner) runOnce(ctx context.Context, job *models.Job) result {
	tenant, owner, err := r.owner(ctx, job)
	if err != nil {
		return result{failure: err.Error()}
	}
	sr, err := r.d.Svc.Scripts.RunScheduled(ctx, owner, job.ID)
	switch {
	case errors.Is(err, scripts.ErrScheduledBusy), errors.Is(err, scripts.ErrTooManyRuns):
		return result{deferred: true}
	case errors.Is(err, services.ErrScriptRetired):
		return result{failure: "the script this job ran was retired", retired: true}
	case err != nil:
		return result{failure: services.ScriptErrorText(err)}
	case !sr.Run.Outcome.OK():
		return result{failure: "the script failed: " + scripts.Clip(failureText(sr.Run.Outcome), 1500)}
	}
	if err := r.deliver(ctx, tenant, owner, sr); err != nil {
		return result{failure: "the script ran, but its output could not be delivered: " + scripts.OneLine(err.Error(), 300)}
	}
	return result{}
}

func failureText(o *scripts.Outcome) string {
	text := o.Failure()
	if o.Stderr != "" {
		text += "\n" + o.Stderr
	}
	return text
}

// owner builds the caller a job acts as: the person who created it, with
// the roles they hold now, marked as a job.
func (r *runner) owner(ctx context.Context, job *models.Job) (*models.Tenant, *services.Caller, error) {
	tenant, err := models.GetTenantByID(ctx, r.d.Pool, job.TenantID)
	if err != nil || tenant == nil {
		return nil, nil, errors.Join(errors.New("the job's workspace could not be loaded"), err)
	}
	user, err := models.GetUserByID(ctx, r.d.Pool, tenant.ID, job.CreatedBy)
	if err != nil || user == nil {
		return nil, nil, errors.Join(errors.New("the job's owner no longer exists"), err)
	}
	cr, err := services.NewRoleService(r.d.Pool).ResolveCallerRoles(ctx, tenant, user.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving the owner's roles: %w", err)
	}
	return tenant, services.NewAgentCaller(services.NewUserCaller(tenant, user, cr), services.AgentLabel(job.Description)), nil
}

// finish puts the job back on its schedule (or completes a one-time
// job) with this run's error.
func (r *runner) finish(ctx context.Context, job *models.Job, failure string) {
	var lastErr *string
	if failure != "" {
		lastErr = &failure
	}
	var err error
	if job.RunOnce {
		_, err = models.CompleteTask(ctx, r.d.Pool, job.TenantID, job.ID, job.ClaimToken, lastErr)
	} else {
		next, cerr := models.NextCronRun(job.CronExpr, job.Timezone, time.Now())
		if cerr != nil {
			next = time.Now().Add(time.Hour)
		}
		_, err = models.UpdateJobAfterRun(ctx, r.d.Pool, job.TenantID, job.ID, job.ClaimToken, next, lastErr)
	}
	if err != nil {
		slog.Error("recording script job run", "job_id", job.ID, "error", err)
	}
}

// alert counts the run and tells the owner at exactly the AlertAfter-th
// failure in a row, then stays quiet until a run succeeds, when it says
// so once.
func (r *runner) alert(ctx context.Context, job *models.Job, failure string) {
	before, after, err := r.d.Svc.Scripts.JobOutcome(ctx, job.TenantID, job.ID, failure != "")
	if err != nil {
		slog.Error("counting script job failures", "job_id", job.ID, "error", err)
		return
	}
	var text string
	switch {
	case failure != "" && after == AlertAfter:
		text = fmt.Sprintf("Scheduled script job has failed %d times in a row: _%s_\nYou won't hear about it again until it works. Latest error:\n%s",
			AlertAfter, slackEscape(scripts.OneLine(job.Description, 120)), slackEscape(scripts.Fence(failure, 1500)))
	case failure == "" && before >= AlertAfter:
		text = fmt.Sprintf("Scheduled script job is working again: _%s_", slackEscape(scripts.OneLine(job.Description, 120)))
	default:
		return
	}
	if r.d.Alerter == nil {
		slog.Warn("script job alert not sent: no alerter", "job_id", job.ID)
		return
	}
	if err := r.d.Alerter.NotifyJobOwner(ctx, *job, text); err != nil {
		slog.Warn("script job alert not sent", "job_id", job.ID, "error", err)
	}
}
