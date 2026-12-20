package agents

// The runner: one claimed agent_task job becomes one stretch of an agent's
// run, from its start (or from the approval it was waiting on) to wherever
// it stops next.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
)

// historyLimit is how many activity-log entries a run is shown.
const historyLimit = 200

// SlackFactory builds the Slack client a run posts with. Production
// decrypts the tenant's bot token; tests hand back a capturing client.
type SlackFactory func(ctx context.Context, tenant *models.Tenant) (*kitslack.Client, error)

// runner is the scheduler.JobRunner for job_type 'agent_task'.
type runner struct{ app *AgentsApp }

func (r *runner) JobType() string { return string(models.JobTypeAgentTask) }

// Run executes one claimed job. Like the other runners it owns the job
// row's bookkeeping, and reports failures on the run and the task rather
// than to the scheduler.
func (r *runner) Run(ctx context.Context, job *models.Job) error {
	var lastError *string
	if err := r.app.execute(ctx, job); err != nil {
		slog.Error("agent run failed", "job_id", job.ID, "tenant_id", job.TenantID, "error", err)
		msg := err.Error()
		lastError = &msg
	}
	// Detached: a shutdown cancels ctx, and a job left 'running' is only
	// handed back by the startup recovery, long after.
	rctx, cancel := detached(ctx)
	defer cancel()
	rel, err := models.ReleaseAgentTaskJob(rctx, r.app.pool, job.TenantID, job.ID, job.ClaimToken, lastError)
	switch {
	case err != nil:
		slog.Error("releasing agent run job", "job_id", job.ID, "error", err)
	case rel.Requeued && r.app.svc.kicker != nil:
		// Its approval card was answered while this stretch was still
		// running; the next stretch is due now.
		r.app.svc.kicker.Kick()
	}
	return nil
}

// runCtx is everything one stretch of a run needs, loaded up front.
type runCtx struct {
	job     *models.Job
	run     *Run
	tenant  *models.Tenant
	agent   *Agent
	user    *models.User
	task    *task.Task
	session *models.Session
	resumed bool
	// parked is set when the stretch ended waiting on an approval card:
	// the work is still in hand, so the status reactions stay as they are.
	parked bool
	// payload is what the run's trigger built for it at its start: data
	// the code gathered (a batch of mail), put in the first user message.
	payload string
	// recovery is set when this stretch carries on a run another Kit
	// process left running (run_recover.go).
	recovery *recovery
}

// execute runs one stretch. An error return means the run could not be
// carried out at all; outcomes of a run that did happen (finished, parked
// on a card, out of turns) are recorded and return nil.
func (a *AgentsApp) execute(ctx context.Context, job *models.Job) error {
	if a.agent == nil || a.slackFor == nil {
		return errors.New("agents app is not configured; cannot run")
	}
	rc, err := a.loadRun(ctx, job)
	if err != nil || rc == nil {
		return err
	}
	// However this stretch ends, the message that asked for the work
	// should say where it stands.
	defer func() {
		if rc.task != nil && !rc.parked {
			a.svc.reflectOutcome(ctx, rc.tenant.ID, rc.task.ID)
		}
	}()
	ctx, key := a.stampKey(ctx, rc)
	if stop, err := a.preflight(ctx, rc); stop || err != nil {
		return err
	}
	if stop, err := a.preparePayload(ctx, rc); stop || err != nil {
		return err
	}
	if err := a.openSession(ctx, rc); err != nil {
		return a.failRun(a.noStrike(ctx, rc), rc, "could not start: "+err.Error())
	}
	modelRef, err := ParseModelRef(rc.agent.DefaultModel)
	if err != nil {
		return a.failRun(a.noStrike(ctx, rc), rc, err.Error())
	}
	modelID := modelRef.ModelID()
	started, err := a.startRun(ctx, rc, modelID, key)
	if err != nil || !started {
		rc.parked = true // not ours to report on
		return err       // not started: another scheduler has this run
	}
	if !rc.resumed {
		a.svc.markWorking(ctx, rc.task)
	}
	// The run's sandbox workspace: opened only if a workspace tool is
	// called (a resumed run gets back the one it had), and saved and
	// closed by endWork however the stretch ends.
	workCtx, endWork := a.svc.beginWork(ctx, rc)
	defer endWork(false)
	in, err := a.buildRunInput(ctx, rc, modelID)
	if err != nil {
		return a.failRun(a.noStrike(ctx, rc), rc, err.Error())
	}
	var used usageDelta
	in.OnUsage = func(model string, u anthropic.Usage) { used.add(rc.run.ID, model, u) }
	workCtx = withSubagentEnv(workCtx, a.subagentEnvFor(rc, in, modelID, &used))

	res, runErr := a.agent.RunWithResult(workCtx, in)
	return a.afterLoop(ctx, rc, endWork, res, runErr, used)
}

// subagentEnvFor is what the run's run_subagent calls work from: the
// run's own session, caller context, grants and model, and the tally its
// spend is charged to.
func (a *AgentsApp) subagentEnvFor(rc *runCtx, in agent.RunInput, modelID string, used *usageDelta) *subagentEnv {
	return &subagentEnv{
		loop: a.agent, tenant: rc.tenant, user: rc.user, session: rc.session,
		job: in.Job, tools: slices.Clone(in.OnlyTools), model: modelID,
		slack: in.Slack, channel: in.Channel, threadTS: in.ThreadTS,
		spend: &runSpend{
			pool: a.pool, tenant: rc.tenant.ID, agent: rc.agent.UserID, runID: rc.run.ID,
			agentNm: rc.agent.Name, tz: rc.tenant.Timezone, budget: rc.agent.DailyBudgetUSD, used: used,
		},
	}
}

// afterLoop ends a stretch once the agent loop has returned: the
// workspace is saved and closed (or, on shutdown, saved and handed off),
// and how the stretch ended is recorded. That happens even if ctx was
// cancelled under the run: a run left 'running' holds its task's live
// slot until the stuck-run sweep finds it.
func (a *AgentsApp) afterLoop(ctx context.Context, rc *runCtx, endWork func(bool), res agent.RunResult, runErr error, used usageDelta) error {
	interrupted := ctx.Err() != nil
	endWork(res.Halted)
	if a.svc.work.tookHandOff(rc.run.ID) {
		return a.handBack(ctx, rc, used) // Kit is shutting down
	}
	sctx, cancel := detached(ctx)
	defer cancel()
	if err := addRunUsage(sctx, a.pool, rc.tenant.ID, rc.run.ID, used); err != nil {
		slog.Error("recording agent run usage", "run_id", rc.run.ID, "error", err)
	}
	err := a.settle(sctx, rc, res, runErr, interrupted)
	a.svc.work.noteOnRun(sctx, rc.run) // kept-file problems of a run whose task is gone
	return err
}

// startRun marks the run running in its session: started, or carried on
// from where another Kit process left it.
func (a *AgentsApp) startRun(ctx context.Context, rc *runCtx, modelID string, key anthropic.KeyInfo) (bool, error) {
	if rc.recovery != nil {
		return markRunResumed(ctx, a.pool, rc.tenant.ID, rc.run.ID, rc.session.ID)
	}
	return markRunStarted(ctx, a.pool, rc.tenant.ID, rc.run.ID, rc.session.ID, modelID, key)
}

// stampKey puts the tenant's own Anthropic key (if it has one) on the
// run's context. The scheduler stamped ctx already; stamping here as well
// means the key recorded on the run is the one the loop will use.
func (a *AgentsApp) stampKey(ctx context.Context, rc *runCtx) (context.Context, anthropic.KeyInfo) {
	ctx = llmkeys.Stamp(ctx, a.pool, a.enc, rc.tenant.ID)
	return ctx, a.agent.LLM().KeyInfo(ctx)
}

// add tallies one model response. A model Kit has no price for is charged
// at the dearest rate it knows: the daily budget is a safety limit, and a
// run that costs nothing on paper would never trip it.
func (u *usageDelta) add(runID uuid.UUID, model string, x anthropic.Usage) {
	u.In += x.InputTokens
	u.Out += x.OutputTokens
	u.CacheRead += x.CacheReadInputTokens
	u.CacheWrite += x.CacheCreationInputTokens
	usd, known := anthropic.EstimateCostOrMax(model, x)
	u.CostUSD += usd
	if !known && !u.warned {
		u.warned = true
		slog.Warn("agent run uses a model with no known price; charging it at the highest known rate",
			"run_id", runID, "model", model)
	}
}

// loadRun finds the run a job carries and the rows it needs. A nil runCtx
// with a nil error means there is nothing to do.
func (a *AgentsApp) loadRun(ctx context.Context, job *models.Job) (*runCtx, error) {
	run, err := getRunByJob(ctx, a.pool, job.TenantID, job.ID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, fmt.Errorf("job %s has no agent run", job.ID)
	}
	if !run.IsLive() {
		return nil, nil //nolint:nilnil // a finished run requeued late: nothing to do
	}
	rc := &runCtx{job: job, run: run}
	if rc.tenant, err = models.GetTenantByID(ctx, a.pool, job.TenantID); err != nil || rc.tenant == nil {
		return nil, fmt.Errorf("loading tenant: %w", errors.Join(err, services.ErrNotFound))
	}
	if rc.agent, err = getAgent(ctx, a.pool, job.TenantID, run.AgentUserID); err != nil || rc.agent == nil {
		return nil, fmt.Errorf("loading agent: %w", errors.Join(err, ErrAgentNotFound))
	}
	if rc.user, err = models.GetUserByID(ctx, a.pool, job.TenantID, run.AgentUserID); err != nil || rc.user == nil {
		return nil, fmt.Errorf("loading agent user: %w", errors.Join(err, services.ErrNotFound))
	}
	if run.TaskID != nil {
		rc.task, err = task.Service().GetUnscoped(ctx, job.TenantID, *run.TaskID)
		if err != nil {
			return nil, fmt.Errorf("loading task: %w", err)
		}
	}
	return rc, nil
}

// preflight ends a run that should not call the model at all. stop is true
// when it did.
func (a *AgentsApp) preflight(ctx context.Context, rc *runCtx) (stop bool, err error) {
	switch {
	case rc.task == nil:
		// Checked first: a running run with no task cannot be resumed
		// (the prompt is built from the task), so it ends here.
		if rc.run.Status == StatusRunning {
			return true, a.failRun(ctx, rc, interruptedText)
		}
		return true, a.failRun(ctx, rc, "the task this run was for no longer exists")
	case rc.run.Status == StatusRunning:
		// Claimed while already running: resumed in its sandbox when
		// that is safe, left alone when another stretch may still have
		// it, ended as interrupted otherwise (run_recover.go).
		return a.resumeOrEnd(ctx, rc)
	case task.IsClosed(rc.task.Status):
		_, err := endRun(ctx, a.pool, rc.tenant.ID, rc.run.ID, StatusCompleted,
			"The task was already closed, so the agent did not run.", "")
		return true, err
	case rc.agent.DeletedAt != nil || !rc.agent.Enabled:
		return true, a.failRun(ctx, rc, rc.agent.Name+" was disabled before it could run")
	}
	if stop, err := a.untrustedStart(ctx, rc); stop || err != nil {
		return true, err
	}
	return a.overBudgetAtStart(ctx, rc)
}

// openSession continues the session a run was parked in, or starts one.
func (a *AgentsApp) openSession(ctx context.Context, rc *runCtx) error {
	if rc.recovery != nil {
		return a.resumeSession(ctx, rc)
	}
	if rc.run.Status == StatusWaitingDecision {
		if rc.run.SessionID == nil {
			return errors.New("waiting run has no session to resume")
		}
		s, err := models.GetSession(ctx, a.pool, rc.tenant.ID, *rc.run.SessionID)
		if err != nil || s == nil {
			return fmt.Errorf("loading session to resume: %w", errors.Join(err, services.ErrNotFound))
		}
		rc.session, rc.resumed = s, true
		return nil
	}
	s, err := models.CreateAgentSession(ctx, a.pool, rc.tenant.ID, rc.job.ChannelID,
		agentSessionPrefix+rc.run.ID.String(), rc.user.ID, rc.agent.Name)
	if err != nil {
		return err
	}
	rc.session = s
	return nil
}

// buildRunInput assembles the agent loop's input for this stretch.
func (a *AgentsApp) buildRunInput(ctx context.Context, rc *runCtx, modelID string) (agent.RunInput, error) {
	policy, err := models.ParseConfigPolicy(rc.job.Config)
	if err != nil {
		return agent.RunInput{}, fmt.Errorf("parsing run policy: %w", err)
	}
	if policy == nil || policy.AllowedTools == nil {
		// Never run an agent unrestricted because its job lost its config.
		return agent.RunInput{}, errors.New("run has no tool policy")
	}
	var cfg runJobConfig
	if err := json.Unmarshal(rc.job.Config, &cfg); err != nil {
		return agent.RunInput{}, fmt.Errorf("parsing run config: %w", err)
	}
	// Whatever the run posts goes out under the agent's name and icon.
	slack, err := a.slackFor(ctx, rc.tenant)
	if err != nil {
		return agent.RunInput{}, fmt.Errorf("building slack client: %w", err)
	}
	slack = asAgent(slack, rc.agent)
	roleName, err := task.Service().RoleName(ctx, rc.task)
	if err != nil {
		return agent.RunInput{}, err
	}
	banner, policy, err := a.mailGuard(ctx, rc, policy)
	if err != nil {
		return agent.RunInput{}, err
	}
	policy, delegated, err := a.subjectToolGuard(ctx, rc, policy)
	if err != nil {
		return agent.RunInput{}, err
	}
	gateRole := gateRoles(roleName)
	if delegated {
		gateRole = nil // a delegated run's cards go to the person alone
	}
	reply := cfg.replyTarget(rc.task)
	userText, err := a.runUserText(ctx, rc, roleName)
	if err != nil {
		return agent.RunInput{}, err
	}
	return agent.RunInput{
		Slack:     slack,
		Responder: responderFor(slack, rc, reply),
		Tenant:    rc.tenant,
		User:      rc.user,
		Session:   rc.session,
		Channel:   reply.Channel,
		ThreadTS:  reply.ThreadTS,
		UserText:  userText,
		Job: &agent.JobContext{
			ID:             rc.job.ID,
			Label:          rc.agent.Name,
			SkipTaskPrompt: true,
			Policy:         policy,
			// Approval cards go to the team that owns the task, and a
			// Skip has to wake this run just as an Approve does.
			GateRoleScopes:   gateRole,
			GateResumeOnSkip: true,
			// The subject, when the run has one, is what opens the
			// agent's memory about that person.
			SubjectUserID: rc.run.OnBehalfOf,
			RunTaskID:     rc.run.TaskID,
			GateBanner:    banner,
		},
		SystemSuffix:  a.runSystemSuffix(ctx, rc, cfg.replyTo()),
		Model:         modelID,
		MaxIterations: rc.agent.MaxTurnsPerRun,
		TerminalOnly:  []string{toolFinishTaskRun},
		StopOnHalt:    true,
		ThreadReply:   reply.ok(),
		OnlyTools:     *policy.AllowedTools,
		LimitPrompt:   mustRender("user_agent_limit.tmpl", map[string]any{"MaxTurns": rc.agent.MaxTurnsPerRun}),
	}, nil
}

// settle records how a stretch ended. interrupted is true when the
// scheduler's context was cancelled under the run.
func (a *AgentsApp) settle(ctx context.Context, rc *runCtx, res agent.RunResult, runErr error, interrupted bool) error {
	if interrupted || isInfraError(runErr) {
		ctx = markInfra(ctx) // the trigger's Settled hook is told it was not the work's fault
	}
	// finish_task_run (or the task being closed under it) may already have
	// ended the run; then there is nothing left to record.
	current, err := getRun(ctx, a.pool, rc.tenant.ID, rc.run.ID)
	if err != nil {
		return err
	}
	if current == nil || !current.IsLive() {
		return nil
	}
	switch {
	case res.Halted:
		return a.park(ctx, rc)
	case interrupted:
		return a.failRun(ctx, rc, interruptedText)
	case runErr != nil:
		return a.failRun(ctx, rc, "the run hit an error: "+runErr.Error())
	case res.HitLimit:
		return a.stopAtLimit(ctx, rc, res.LimitSummary)
	}
	said := ""
	if res.FinalText != "" {
		said = "\n\nThe last thing it said:\n" + res.FinalText
	}
	return a.endWithNote(ctx, rc, StatusFailed, "", "ended without finish_task_run",
		rc.agent.Name+" stopped without finishing this task properly, so it has been blocked for someone to look at."+said,
		"Agent stopped without finishing")
}

// park leaves a run waiting on the approval card it just filed. If the
// task was closed while the run was working, the close hook found nothing
// waiting to cancel, so the card is cancelled here instead: nobody should
// be asked to approve work on a finished task.
func (a *AgentsApp) park(ctx context.Context, rc *runCtx) error {
	rc.parked = true
	if err := markRunWaiting(ctx, a.pool, rc.tenant.ID, rc.run.ID); err != nil {
		return err
	}
	if rc.task == nil {
		return nil
	}
	t, err := task.Service().GetUnscoped(ctx, rc.tenant.ID, rc.task.ID)
	if err != nil {
		return fmt.Errorf("reloading task: %w", err)
	}
	if !task.IsClosed(t.Status) {
		return nil
	}
	return a.svc.endForClosedTask(ctx, rc.run)
}

// stopAtLimit ends a run that used all its turns: stopped_limit, with the
// agent's own account of what is done and what is left.
func (a *AgentsApp) stopAtLimit(ctx context.Context, rc *runCtx, summary string) error {
	if summary == "" {
		summary = "(It gave no summary of where it got to.)"
	}
	note := fmt.Sprintf("%s stopped at its limit of %d turns for one run, before finishing.\n\n%s",
		rc.agent.Name, rc.agent.MaxTurnsPerRun, summary)
	return a.endWithNote(ctx, rc, StatusStoppedLimit, summary, "", note, "Agent stopped at its turn limit")
}

// failRun ends a run as failed and tells the task why.
func (a *AgentsApp) failRun(ctx context.Context, rc *runCtx, why string) error {
	return a.endWithNote(ctx, rc, StatusFailed, "", why,
		fmt.Sprintf("%s could not finish this task: %s", rc.agent.Name, why), "Agent run failed")
}

// endWithNote ends the run, then leaves the fallback comment and blocks
// the task. It only writes the note if this call is what ended the run.
func (a *AgentsApp) endWithNote(ctx context.Context, rc *runCtx, status, summary, errText, note, reason string) error {
	// The quiet form: execute reflects the outcome in Slack once, on its
	// way out.
	_, err := a.svc.endWithNoteQuiet(ctx, rc.run, status, summary, errText, note, reason)
	return err
}

// untrustedStart fails a run on a task whose trigger reads untrusted
// input when its agent now holds a tool that leaves Kit.
func (a *AgentsApp) untrustedStart(ctx context.Context, rc *runCtx) (bool, error) {
	if rc.task == nil {
		return false, nil
	}
	why, err := a.svc.untrustedAtRunStart(ctx, rc.tenant.ID, rc.agent.UserID, rc.task.UntrustedInput)
	if err != nil || why == "" {
		return false, err
	}
	return true, a.failRun(ctx, rc, why)
}

// gateRoles is where a run's approval cards go: the task's role, or, for a
// personal task, nowhere by role (its cards go to the person alone).
func gateRoles(roleName string) []string {
	if roleName == "" {
		return nil
	}
	return []string{roleName}
}

// noStrike marks a failure that came before the model was ever called with
// what a trigger's payload gathered, so the kind's Settled hook does not
// count it against the work (the mail was never read).
func (a *AgentsApp) noStrike(ctx context.Context, rc *runCtx) context.Context {
	if rc.payload != "" {
		return markInfra(ctx)
	}
	return ctx
}
