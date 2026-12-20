package agents

// The wake path: a task event that concerns an agent becomes a queued run.
// The task app calls in through task.OnAgentWork; nothing here calls the
// model.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/delegations"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// checkAssign is task.OnAgentWork.CheckAssign. Assigning a task to an
// agent is what makes it work, so it is checked before the task is
// written: the task's role has to be one of the agent's, and whoever is
// assigning has to be an admin or share a role with it.
//
// taskOwner is asked for only once the assignee is known to be an agent:
// giving a task to a person needs nothing from the task's scope.
func (s *AgentService) checkAssign(ctx context.Context, c *services.Caller, taskOwner func() (uuid.UUID, uuid.UUID, error), assigneeID uuid.UUID) (bool, error) {
	a, err := getAgent(ctx, s.pool, c.TenantID, assigneeID)
	if err != nil {
		return false, err
	}
	if a == nil {
		return false, nil // a person
	}
	roleID, subject, err := taskOwner()
	if err != nil {
		return true, err
	}
	if roleID == uuid.Nil {
		return true, s.checkPersonalAssign(ctx, c.TenantID, a, subject)
	}
	if a.DeletedAt != nil {
		return true, errors.New("that agent has been deleted; pick another assignee")
	}
	if !a.Enabled {
		return true, fmt.Errorf("%s is disabled and can't take work; pick another assignee", a.Name)
	}
	explicit, _, err := agentRoles(ctx, s.pool, c.TenantID, a.UserID)
	if err != nil {
		return true, err
	}
	// The task's role may be the implicit member role, which every user
	// (agents included) holds. The caller's side of the check may not:
	// member is not something anyone decided about this agent.
	held, err := models.GetUserRoleIDs(ctx, s.pool, c.TenantID, a.UserID)
	if err != nil {
		return true, err
	}
	if !slices.Contains(held, roleID) {
		return true, fmt.Errorf("%s doesn't work in the role that owns this task; give it that role (set_agent_roles) or pick another assignee", a.Name)
	}
	if c.IsAdmin {
		return true, nil
	}
	for _, id := range explicit {
		if slices.Contains(c.RoleIDs, id) {
			return true, nil
		}
	}
	return true, fmt.Errorf("you can only give work to %s if you are an admin or share one of its roles", a.Name)
}

// checkPersonalAssign: a personal task is about one person, so it goes
// only to an agent that is on and that the person has opted in to (through
// a binding of a personal kind). Nobody can hand someone's mail to another
// agent that happens to exist.
func (s *AgentService) checkPersonalAssign(ctx context.Context, tenantID uuid.UUID, a *Agent, subject uuid.UUID) error {
	if a.DeletedAt != nil || !a.Enabled {
		return fmt.Errorf("%s can't take work right now; pick another assignee", a.Name)
	}
	var ok bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM trigger_bindings b
			JOIN trigger_optins o ON o.tenant_id = b.tenant_id AND o.binding_id = b.id
			WHERE b.tenant_id = $1 AND b.agent_user_id = $2 AND b.enabled AND o.user_id = $3 AND o.enabled)`,
		tenantID, a.UserID, subject).Scan(&ok); err != nil {
		return fmt.Errorf("checking who the person has opted in to: %w", err)
	}
	if !ok {
		return fmt.Errorf("this task is about one person and %s is not an agent they have opted in to; pick another assignee", a.Name)
	}
	return nil
}

// onTaskEvent is task.OnAgentWork.Notify. It must not fail the task write
// that triggered it, so everything that goes wrong is logged here.
func (s *AgentService) onTaskEvent(ctx context.Context, ev task.AgentWork) {
	t := ev.Task
	if t == nil || ev.Caller == nil {
		return
	}
	var err error
	if s.mailTaskOffLimits(ctx, t, ev) {
		return
	}
	switch ev.Kind {
	case task.AgentWorkAssigned:
		s.noteVoice(ctx, t, ev.Caller)
		err = s.wake(ctx, t, TriggerTask, ev.Caller.UserID)
	case task.AgentWorkEdited:
		s.noteVoice(ctx, t, ev.Caller)
	case task.AgentWorkComment:
		s.noteVoice(ctx, t, ev.Caller)
		if !task.IsClosed(t.Status) {
			err = s.wake(ctx, t, TriggerComment, ev.Caller.UserID)
		}
	case task.AgentWorkReopened:
		s.noteVoice(ctx, t, ev.Caller)
		if !task.IsClosed(t.Status) {
			err = s.wake(ctx, t, TriggerTask, ev.Caller.UserID)
		}
	case task.AgentWorkClosed:
		err = s.onTaskClosed(ctx, t)
		// Inside a person's complete/cancel request: Slack waits. An
		// agent closing its own task is inside its run, which reflects
		// the outcome when the stretch ends.
		if !ev.Caller.AgentUser {
			s.reflectOutcomeDetached(ctx, t.TenantID, t.ID)
		}
	}
	if err != nil {
		slog.Error("agent wake hook failed", "kind", ev.Kind, "task_id", t.ID, "tenant_id", t.TenantID, "error", err)
	}
}

// mailTaskOffLimits reports an event on a task that carries a person's mail
// through a delegation (a routed task, about that person) from someone who
// is neither that person nor an agent: an admin who can see the task, say.
// It wakes nothing and is not noted as the voice behind the work, so only
// the person can steer a run that reads their mail.
func (s *AgentService) mailTaskOffLimits(ctx context.Context, t *task.Task, ev task.AgentWork) bool {
	if t.OnBehalfOf == nil || t.AssigneeUserID == nil || ev.Kind == task.AgentWorkClosed {
		return false
	}
	if ev.Caller.AgentUser || ev.Caller.UserID == *t.OnBehalfOf {
		return false
	}
	delegated, err := delegations.HasAny(ctx, s.pool, t.TenantID, *t.OnBehalfOf, *t.AssigneeUserID)
	return err != nil || delegated
}

// wake queues a run for the task's assignee if that is a live agent.
func (s *AgentService) wake(ctx context.Context, t *task.Task, trigger string, requestedBy uuid.UUID) error {
	if t.AssigneeUserID == nil {
		return nil
	}
	a, err := getAgent(ctx, s.pool, t.TenantID, *t.AssigneeUserID)
	if err != nil || a == nil {
		return err
	}
	_, err = s.Enqueue(ctx, a.UserID, t, trigger, &requestedBy)
	return err
}

// onTaskClosed ends runs that were waiting on an approval for a task that
// is now closed, and cancels their cards: nobody should be asked to
// approve work on a finished task.
func (s *AgentService) onTaskClosed(ctx context.Context, t *task.Task) error {
	runs, err := liveRunsForTask(ctx, s.pool, t.TenantID, t.ID)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.Status != StatusWaitingDecision {
			continue // a queued or running run notices for itself
		}
		if err := s.endForClosedTask(ctx, &r); err != nil {
			return err
		}
	}
	return nil
}

// endForClosedTask cancels a run's pending cards and ends it, because its
// task is closed: nothing it was waiting to do should happen now.
func (s *AgentService) endForClosedTask(ctx context.Context, r *Run) error {
	if r.JobID != nil {
		if _, err := cards.CancelPendingForJob(ctx, r.TenantID, *r.JobID); err != nil {
			return err
		}
	}
	_, err := endRun(ctx, s.pool, r.TenantID, r.ID, StatusCompleted,
		"The task was closed while this run was waiting for approval, so the approval card was cancelled.", "")
	return err
}

// EnqueueResult says what Enqueue did.
type EnqueueResult struct {
	// Run is the run that was written: queued, or refused (skipped_*).
	// Nil when nothing was queued: the agent is switched off, or the task
	// already has a live run (which then has the wake recorded on it).
	Run *Run
}

// refusal is why a run was not queued.
type refusal struct {
	status string
	note   string
}

// Enqueue queues one run of an agent on a task. In one transaction it
// checks the agent is enabled, that it has runs left on this task and
// budget left today, then writes the agent_runs row and the run-once jobs
// row that carries it. A run refused by a limit is recorded as skipped,
// and the task gets a comment and is blocked so a person sees why nothing
// happened.
func (s *AgentService) Enqueue(ctx context.Context, agentID uuid.UUID, t *task.Task, trigger string, requestedBy *uuid.UUID) (EnqueueResult, error) {
	tenant, err := models.GetTenantByID(ctx, s.pool, t.TenantID)
	if err != nil || tenant == nil {
		return EnqueueResult{}, fmt.Errorf("loading tenant: %w", errors.Join(err, services.ErrNotFound))
	}
	var run *Run
	var why *refusal
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var txErr error
		run, why, txErr = s.enqueueTx(ctx, tx, tenant, agentID, t, trigger, requestedBy)
		return txErr
	})
	if isLiveRunConflict(err) {
		// Lost a race with another wake for the same task. That run has
		// not started, so it will read whatever this one would have.
		return EnqueueResult{}, nil
	}
	if err != nil {
		return EnqueueResult{}, err
	}
	switch {
	case why != nil:
		s.noteAndBlock(ctx, t.TenantID, agentID, t.ID, why.note, "Agent run refused: "+why.status)
		s.reflectOutcomeDetached(ctx, t.TenantID, t.ID)
		s.settleRun(ctx, t.TenantID, run.ID, run.Status) // refused: it never queued, so never ended
	case run != nil && s.kicker != nil:
		s.kicker.Kick()
	}
	return EnqueueResult{Run: run}, nil
}

func (s *AgentService) enqueueTx(
	ctx context.Context, tx pgx.Tx, tenant *models.Tenant, agentID uuid.UUID,
	t *task.Task, trigger string, requestedBy *uuid.UUID,
) (*Run, *refusal, error) {
	// Lock the profile so two wakes for one agent count runs and spend one
	// after the other, not both against the same snapshot.
	if _, err := tx.Exec(ctx,
		`SELECT 1 FROM agent_profiles WHERE tenant_id = $1 AND user_id = $2 FOR UPDATE`,
		tenant.ID, agentID); err != nil {
		return nil, nil, fmt.Errorf("locking agent profile: %w", err)
	}
	a, err := getAgent(ctx, tx, tenant.ID, agentID)
	if err != nil {
		return nil, nil, err
	}
	if a == nil || a.DeletedAt != nil || !a.Enabled {
		return nil, nil, nil
	}
	live, err := liveRunsForTask(ctx, tx, tenant.ID, t.ID)
	if err != nil {
		return nil, nil, err
	}
	if len(live) > 0 {
		// The task's one live slot is taken. Leave a note on that run: if
		// it starts a stretch after this it will read the task and see
		// what this wake was about, and if it ends first a follow-up run
		// is queued (followUp).
		return nil, nil, requestWake(ctx, tx, tenant.ID, live[0].ID, requestedBy)
	}
	run := &Run{
		ID: uuid.New(), TenantID: tenant.ID, AgentUserID: a.UserID, TaskID: &t.ID,
		Trigger: trigger, RequestedBy: requestedBy, OnBehalfOf: t.OnBehalfOf,
		Model: a.DefaultModel, Status: StatusQueued,
	}
	why, err := s.checkLimits(ctx, tx, tenant, a, t.ID)
	if err != nil {
		return nil, nil, err
	}
	if why != nil {
		now := time.Now()
		run.Status, run.Summary, run.FinishedAt = why.status, why.note, &now
		return run, why, insertRun(ctx, tx, run)
	}
	job, err := s.insertRunJob(ctx, tx, tenant, a, t, run.ID)
	if err != nil {
		return nil, nil, err
	}
	run.JobID = &job.ID
	return run, nil, insertRun(ctx, tx, run)
}

// checkLimits returns why the agent may not run on this task right now, or
// nil if it may.
func (s *AgentService) checkLimits(ctx context.Context, tx pgx.Tx, tenant *models.Tenant, a *Agent, taskID uuid.UUID) (*refusal, error) {
	n, err := countRunsOnTask(ctx, tx, tenant.ID, a.UserID, taskID)
	if err != nil {
		return nil, err
	}
	if n >= a.MaxRunsPerTask {
		return &refusal{StatusSkippedRuns, fmt.Sprintf(
			"%s has already run %d times on this task, which is its limit, so it did not run again. Someone needs to pick this up, or an admin can raise the limit (update_agent max_runs_per_task).",
			a.Name, n)}, nil
	}
	spent, err := spendSince(ctx, tx, tenant.ID, a.UserID, localMidnight(tenant.Timezone, time.Now()))
	if err != nil {
		return nil, err
	}
	if spent >= a.DailyBudgetUSD {
		return &refusal{StatusSkippedBudget, fmt.Sprintf(
			"%s has spent $%.2f today, which reaches its daily budget of $%.2f, so it did not run. It can run again tomorrow, or an admin can raise the budget (update_agent daily_budget_usd).",
			a.Name, spent, a.DailyBudgetUSD)}, nil
	}
	return nil, nil //nolint:nilnil // no refusal and no error: the agent may run
}

// runJobConfig is what an agent_task job carries besides its policy.
// OriginChannel and OriginThread are where the run replies (replyTarget):
// the thread the task was asked in, or the agent's home channel with no
// thread yet.
type runJobConfig struct {
	RunID         uuid.UUID  `json:"run_id"`
	TaskID        *uuid.UUID `json:"task_id,omitempty"`
	OriginChannel string     `json:"origin_channel,omitempty"`
	OriginThread  string     `json:"origin_thread,omitempty"`
}

// policy compiles the tool policy for a run with this config.
func (c runJobConfig) policy(granted []string) *models.Policy {
	return compilePolicy(granted, c.canReply())
}

// Where a run's reply_in_thread posts, as the run prompt is told.
const (
	replyToThread  = "thread"
	replyToChannel = "channel"
)

// canReply reports whether the run has anywhere in Slack to reply.
func (c runJobConfig) canReply() bool { return c.OriginChannel != "" }

// replyTarget is where this stretch of the run replies. The thread a run
// started in its home channel is on the task by the time a later stretch
// runs; the job's config, written when the run was queued, still has none.
func (c runJobConfig) replyTarget(t *task.Task) replyTarget {
	r := replyTarget{Channel: c.OriginChannel, ThreadTS: c.OriginThread}
	if r.ok() && r.ThreadTS == "" && t != nil && t.OriginSlackChannel == r.Channel {
		r.ThreadTS = t.OriginSlackThreadTS
	}
	return r
}

// replyTo names the kind of place the run replies, or "" for nowhere.
func (c runJobConfig) replyTo() string {
	switch {
	case !c.canReply():
		return ""
	case c.OriginThread != "":
		return replyToThread
	}
	return replyToChannel
}

// insertRunJob writes the jobs row for a run, with the policy compiled
// from the agent's grants as they stand now. A later grant or revoke
// rewrites it for as long as the run is live (refreshLivePolicies).
func (s *AgentService) insertRunJob(ctx context.Context, tx pgx.Tx, tenant *models.Tenant, a *Agent, t *task.Task, runID uuid.UUID) (*models.Job, error) {
	granted, err := listGrantedTools(ctx, tx, tenant.ID, a.UserID)
	if err != nil {
		return nil, err
	}
	reply := replyTargetFor(a, t)
	if _, subject, err := task.ScopeOwner(ctx, tenant.ID, t.ScopeID); err != nil || subject != uuid.Nil {
		// A personal task is about one person's private data (and when that
		// cannot be told, assume it is): nothing is posted to the agent's
		// channel and there is no reply tool.
		reply = replyTarget{}
	}
	runCfg := runJobConfig{
		RunID: runID, TaskID: &t.ID,
		OriginChannel: reply.Channel, OriginThread: reply.ThreadTS,
	}
	cfg, err := json.Marshal(runCfg)
	if err != nil {
		return nil, fmt.Errorf("encoding run config: %w", err)
	}
	cfg, err = models.SetConfigPolicy(cfg, runCfg.policy(granted))
	if err != nil {
		return nil, fmt.Errorf("encoding run policy: %w", err)
	}
	tz := tenant.Timezone
	if tz == "" {
		tz = "UTC"
	}
	return models.CreateAgentTaskJobTx(ctx, tx, tenant.ID, a.UserID,
		fmt.Sprintf("%s: %s", a.Name, t.Title), tz, reply.Channel, cfg)
}

// localMidnight is the start of today in the tenant's timezone.
func localMidnight(tz string, now time.Time) time.Time {
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "" {
		loc = time.UTC
	}
	local := now.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
}

// isLiveRunConflict reports a violation of the one-live-run-per-task index.
func isLiveRunConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "agent_runs_one_live_per_task"
}
