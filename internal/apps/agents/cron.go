package agents

// Schedules: a jobs row of type agent_cron, owned by an agent, that
// queues runs on a cron. Firing it is cheap native work and calls no
// model: it writes one agent_runs row and one run-once agent_task job per
// run, which is what the agent lane then claims. So the per-tenant cap on
// that lane applies to the runs, and one subject's slow or failing run
// holds up nobody else's.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// maxStartDelay bounds the random delay before a scheduled run starts, so
// every schedule set to the top of the hour does not start in the same
// second.
const maxStartDelay = 3 * time.Minute

// startDelay picks a run's delay. A variable so tests can run at once.
var startDelay = func() time.Duration { return time.Duration(rand.Int64N(int64(maxStartDelay))) }

// scheduleConfig is what an agent_cron job carries.
type scheduleConfig struct {
	// Instructions is what the agent is told to do each time.
	Instructions string `json:"instructions"`
	// Subjects names a registered agenthooks.SubjectSet: one run per
	// person in it. Empty means a single run with no subject.
	Subjects string `json:"subjects,omitempty"`
}

func parseScheduleConfig(raw []byte) (scheduleConfig, error) {
	var cfg scheduleConfig
	if len(raw) == 0 {
		return cfg, nil
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parsing schedule config: %w", err)
	}
	return cfg, nil
}

// cronRunner is the scheduler.JobRunner for job_type 'agent_cron'.
type cronRunner struct{ app *AgentsApp }

func (r *cronRunner) JobType() string { return string(models.JobTypeAgentCron) }

// Run fires one schedule and sets its next fire from now. A fire missed
// while Kit was down is not made up: the schedule simply fires once, late.
func (r *cronRunner) Run(ctx context.Context, job *models.Job) error {
	svc := r.app.svc
	queued, fireErr := svc.fire(ctx, job)
	var lastError *string
	if fireErr != nil {
		slog.Error("agent schedule fire failed", "job_id", job.ID, "tenant_id", job.TenantID, "error", fireErr)
		msg := fireErr.Error()
		lastError = &msg
	}
	rctx, cancel := detached(ctx)
	defer cancel()
	next, err := models.NextCronRun(job.CronExpr, job.Timezone, time.Now())
	if err != nil {
		if _, perr := models.ParkJob(rctx, svc.pool, job.TenantID, job.ID, job.ClaimToken, "bad cron expression: "+err.Error()); perr != nil {
			slog.Error("parking agent schedule", "job_id", job.ID, "error", perr)
		}
		return nil
	}
	if _, err := models.UpdateJobAfterRun(rctx, svc.pool, job.TenantID, job.ID, job.ClaimToken, next, lastError); err != nil {
		slog.Error("rescheduling agent schedule", "job_id", job.ID, "error", err)
	}
	if queued > 0 && svc.kicker != nil {
		svc.kicker.Kick()
	}
	return nil
}

// fire queues the runs one fire of a schedule calls for and reports how
// many. A schedule whose agent is off or gone queues nothing.
func (s *AgentService) fire(ctx context.Context, job *models.Job) (int, error) {
	cfg, err := parseScheduleConfig(job.Config)
	if err != nil {
		return 0, err
	}
	tenant, err := models.GetTenantByID(ctx, s.pool, job.TenantID)
	if err != nil || tenant == nil {
		return 0, fmt.Errorf("loading tenant: %w", errors.Join(err, services.ErrNotFound))
	}
	subjects := []*uuid.UUID{nil}
	if cfg.Subjects != "" {
		set, ok := agenthooks.SubjectSetByName(cfg.Subjects)
		if !ok {
			return 0, fmt.Errorf("schedule names subject set %q, which does not exist", cfg.Subjects)
		}
		ids, err := set.Subjects(ctx, tenant.ID)
		if err != nil {
			return 0, fmt.Errorf("listing subjects: %w", err)
		}
		subjects = subjects[:0]
		for i := range ids {
			subjects = append(subjects, &ids[i])
		}
	}
	queued := 0
	var errs []error
	for _, subject := range subjects {
		var out cronQueued
		err := s.inTx(ctx, func(tx pgx.Tx) error {
			var txErr error
			out, txErr = s.enqueueCronTx(ctx, tx, tenant, job, subject)
			return txErr
		})
		if err != nil {
			// One subject's failure is its own: the rest still get a run.
			errs = append(errs, err)
			continue
		}
		if out.queued {
			queued++
		}
		if out.overBudget != "" {
			tellAdmins(ctx, tenant.ID, "An agent has spent its daily budget", out.overBudget)
		}
		if out.stop {
			break
		}
	}
	return queued, errors.Join(errs...)
}

// cronQueued is what enqueueCronTx did for one subject.
type cronQueued struct {
	queued bool
	// stop: the agent can't run at all right now (off, or out of budget),
	// so there is no point trying the remaining subjects.
	stop bool
	// overBudget is set the first time in a day the schedule is refused
	// for budget: what to tell the admins.
	overBudget string
}

// enqueueCronTx queues one scheduled run. The guards are the ones a task
// run passes, less the one that needs a task: max_runs_per_task counts
// runs on a task and a scheduled run has none, so what bounds a schedule
// instead is one live run per schedule and subject, the turn limit on
// each run, and the agent's daily budget across all of them.
func (s *AgentService) enqueueCronTx(ctx context.Context, tx pgx.Tx, tenant *models.Tenant, job *models.Job, subject *uuid.UUID) (cronQueued, error) {
	if _, err := tx.Exec(ctx,
		`SELECT 1 FROM agent_profiles WHERE tenant_id = $1 AND user_id = $2 FOR UPDATE`,
		tenant.ID, job.CreatedBy); err != nil {
		return cronQueued{}, fmt.Errorf("locking agent profile: %w", err)
	}
	a, err := getAgent(ctx, tx, tenant.ID, job.CreatedBy)
	if err != nil {
		return cronQueued{}, err
	}
	if a == nil || a.DeletedAt != nil || !a.Enabled {
		return cronQueued{stop: true}, nil
	}
	last, err := lastScheduledRun(ctx, tx, tenant.ID, job.ID, subject)
	if err != nil {
		return cronQueued{}, err
	}
	if last != nil && last.IsLive() {
		orphaned, err := failOrphanedQueued(ctx, tx, last)
		if err != nil {
			return cronQueued{}, err
		}
		if !orphaned {
			return cronQueued{}, nil // the last one is still going
		}
	}
	run := &Run{
		ID: uuid.New(), TenantID: tenant.ID, AgentUserID: a.UserID, Trigger: TriggerCron,
		OnBehalfOf: subject, Model: a.DefaultModel, Status: StatusQueued, ScheduleJobID: &job.ID,
	}
	spent, err := spendSince(ctx, tx, tenant.ID, a.UserID, localMidnight(tenant.Timezone, time.Now()))
	if err != nil {
		return cronQueued{}, err
	}
	if spent >= a.DailyBudgetUSD {
		if anySkippedBudgetSince(ctx, tx, tenant.ID, job.ID, localMidnight(tenant.Timezone, time.Now())) {
			return cronQueued{stop: true}, nil // already said so today
		}
		now := time.Now()
		run.OnBehalfOf = nil
		run.Status, run.FinishedAt = StatusSkippedBudget, &now
		run.Summary = fmt.Sprintf(
			"%s has spent $%.2f today, which reaches its daily budget of $%.2f, so its schedule %q did not run. It runs again tomorrow, or an admin can raise the budget (update_agent daily_budget_usd).",
			a.Name, spent, a.DailyBudgetUSD, job.Description)
		return cronQueued{stop: true, overBudget: run.Summary}, insertRun(ctx, tx, run)
	}
	runJob, err := s.insertCronRunJob(ctx, tx, tenant, a, job, run.ID, subject)
	if err != nil {
		return cronQueued{}, err
	}
	run.JobID = &runJob.ID
	return cronQueued{queued: true}, insertRun(ctx, tx, run)
}

// insertCronRunJob writes the run-once job that carries a scheduled run,
// due after a short random delay.
func (s *AgentService) insertCronRunJob(ctx context.Context, tx pgx.Tx, tenant *models.Tenant, a *Agent, sched *models.Job, runID uuid.UUID, subject *uuid.UUID) (*models.Job, error) {
	granted, err := listGrantedTools(ctx, tx, tenant.ID, a.UserID)
	if err != nil {
		return nil, err
	}
	roles, _, err := agentRoles(ctx, tx, tenant.ID, a.UserID)
	if err != nil {
		return nil, err
	}
	runCfg := runJobConfig{RunID: runID, ScheduleID: &sched.ID}
	// A run about one person keeps out of Slack and can't ask for an
	// approval: both would put what it read of that person's in front of
	// a channel or a whole role. A run with no subject asks the agent's
	// own roles, so with none it has nobody to ask either.
	if subject == nil {
		runCfg.OriginChannel = a.HomeChannel
	}
	runCfg.NoExternal = subject != nil || len(roles) == 0
	cfg, err := json.Marshal(runCfg)
	if err != nil {
		return nil, fmt.Errorf("encoding run config: %w", err)
	}
	if cfg, err = models.SetConfigPolicy(cfg, runCfg.policy(granted)); err != nil {
		return nil, fmt.Errorf("encoding run policy: %w", err)
	}
	tz := tenant.Timezone
	if tz == "" {
		tz = "UTC"
	}
	j, err := models.CreateAgentTaskJobTx(ctx, tx, tenant.ID, a.UserID,
		fmt.Sprintf("%s: %s", a.Name, sched.Description), tz, runCfg.OriginChannel, cfg)
	if err != nil {
		return nil, err
	}
	if d := startDelay(); d > 0 {
		if err := models.PostponeJobTx(ctx, tx, tenant.ID, j.ID, d); err != nil {
			return nil, err
		}
	}
	return j, nil
}

// withoutExternal drops the granted tools that leave Kit.
func withoutExternal(granted []string) []string {
	out := make([]string, 0, len(granted))
	for _, name := range granted {
		if effect, ok := ToolEffect(name); ok && effect == services.EffectExternal {
			continue
		}
		out = append(out, name)
	}
	return out
}

// lastScheduledRun returns the newest run a schedule queued for a subject
// (or for nobody), or nil.
func lastScheduledRun(ctx context.Context, q querier, tenantID, scheduleID uuid.UUID, subject *uuid.UUID) (*Run, error) {
	return scanRun(q.QueryRow(ctx, `
		SELECT `+runColumns+` FROM agent_runs
		WHERE tenant_id = $1 AND schedule_job_id = $2 AND on_behalf_of IS NOT DISTINCT FROM $3
		  AND status <> 'skipped_budget'
		ORDER BY created_at DESC LIMIT 1`, tenantID, scheduleID, subject))
}

// anySkippedBudgetSince reports whether a schedule already has a
// skipped_budget row since a point in time, so a schedule that fires
// every few minutes records running out of budget once a day, not once a
// fire.
func anySkippedBudgetSince(ctx context.Context, q querier, tenantID, scheduleID uuid.UUID, since time.Time) bool {
	var ok bool
	err := q.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM agent_runs
			WHERE tenant_id = $1 AND schedule_job_id = $2 AND status = 'skipped_budget'
			  AND created_at >= $3)`, tenantID, scheduleID, since).Scan(&ok)
	return err == nil && ok
}
