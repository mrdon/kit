package agents

// Running a scheduled run: the same loop, budget, persona and finish tool
// as a run on a task, with the schedule's instructions where the task
// would be and the summary kept on the run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/tools"
)

// isCron reports whether the run came from a schedule and so has no task.
func (rc *runCtx) isCron() bool {
	return rc.run.TaskID == nil && rc.run.Trigger == TriggerCron
}

// cronCtx is what a scheduled run needs beyond runCtx.
type cronCtx struct {
	cfg      runJobConfig
	name     string // the schedule's label
	schedule scheduleConfig
	brief    string
	set      *agenthooks.SubjectSet
}

// executeCron runs one stretch of a scheduled run and, if that makes
// three failures in a row, says so.
func (a *AgentsApp) executeCron(ctx context.Context, rc *runCtx) error {
	err := a.runCron(ctx, rc)
	if !rc.parked {
		sctx, cancel := detached(ctx)
		defer cancel()
		a.alertIfFailing(sctx, rc)
	}
	return err
}

func (a *AgentsApp) runCron(ctx context.Context, rc *runCtx) error {
	ctx = llmkeys.Stamp(ctx, a.pool, a.enc, rc.tenant.ID)
	key := a.agent.LLM().KeyInfo(ctx)
	if stop, err := a.preflight(ctx, rc); stop || err != nil {
		return err
	}
	cc, stop, err := a.prepareCron(ctx, rc)
	if stop || err != nil {
		return err
	}
	if err := a.openSession(ctx, rc); err != nil {
		return a.failRun(ctx, rc, "could not start: "+err.Error())
	}
	modelRef, err := ParseModelRef(rc.agent.DefaultModel)
	if err != nil {
		return a.failRun(ctx, rc, err.Error())
	}
	modelID := modelRef.ModelID()
	started, err := a.startRun(ctx, rc, modelID, key)
	if err != nil || !started {
		return err // not started: another scheduler has this run
	}
	// A scheduled run gets the same workspace a task run does: opened on
	// its first workspace-tool call, with the kept files this run may see
	// (its subject's, when it has one), saved and closed by endWork.
	workCtx, endWork := a.svc.beginWork(ctx, rc)
	defer endWork(false)
	in, err := a.buildCronInput(ctx, rc, cc, modelID)
	if err != nil {
		return a.failRun(ctx, rc, err.Error())
	}
	var used usageDelta
	in.OnUsage = func(model string, u anthropic.Usage) { used.add(rc.run.ID, model, u) }

	res, runErr := a.agent.RunWithResult(workCtx, in)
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
	err = a.settle(sctx, rc, res, runErr, interrupted)
	a.svc.work.noteOnRun(sctx, rc.run)
	a.cronSettled(sctx, rc, cc, interrupted || isInfraError(runErr))
	return err
}

// prepareCron loads the run's schedule and, on a fresh run, lets the
// subject set gather what the run is about before any model call. stop is
// true when the run was ended here.
func (a *AgentsApp) prepareCron(ctx context.Context, rc *runCtx) (*cronCtx, bool, error) {
	cc := &cronCtx{}
	if err := json.Unmarshal(rc.job.Config, &cc.cfg); err != nil {
		return nil, true, a.failRun(ctx, rc, "its run config could not be read")
	}
	var sched *models.Job
	if cc.cfg.ScheduleID != nil {
		sched, _ = models.GetJob(ctx, a.pool, rc.tenant.ID, *cc.cfg.ScheduleID)
	}
	if sched == nil {
		return nil, true, a.failRun(ctx, rc, "the schedule this run came from was deleted")
	}
	var err error
	if cc.schedule, err = parseScheduleConfig(sched.Config); err != nil {
		return nil, true, a.failRun(ctx, rc, err.Error())
	}
	cc.name = sched.Description
	if cc.schedule.Subjects == "" || rc.run.OnBehalfOf == nil {
		return cc, false, nil
	}
	set, ok := agenthooks.SubjectSetByName(cc.schedule.Subjects)
	if !ok {
		return nil, true, a.failRun(ctx, rc, "its subject set no longer exists")
	}
	cc.set = &set
	if set.Prepare == nil || rc.run.Status == StatusWaitingDecision || rc.recovery != nil {
		return cc, false, nil // a resumed run already has its brief
	}
	prep, err := set.Prepare(ctx, cc.hookRun(rc))
	if err != nil {
		return nil, true, a.failRun(ctx, rc, "could not gather what to work on: "+err.Error())
	}
	if prep.Skip != "" {
		// Nothing to do: the run ends here without a session or a model
		// call, and says why.
		_, err := endRun(ctx, a.pool, rc.tenant.ID, rc.run.ID, StatusCompleted, prep.Skip, "")
		return nil, true, err
	}
	cc.brief = prep.Brief
	return cc, false, nil
}

func (cc *cronCtx) hookRun(rc *runCtx) agenthooks.Run {
	return agenthooks.Run{
		TenantID: rc.tenant.ID, AgentUserID: rc.agent.UserID, RunID: rc.run.ID, Subject: *rc.run.OnBehalfOf,
	}
}

// cronSettled tells the subject set how the run ended, once it has.
func (a *AgentsApp) cronSettled(ctx context.Context, rc *runCtx, cc *cronCtx, infra bool) {
	if cc.set == nil || cc.set.Finished == nil {
		return
	}
	now, err := getRun(ctx, a.pool, rc.tenant.ID, rc.run.ID)
	if err != nil || now == nil || now.IsLive() {
		return // parked on an approval: not over yet
	}
	cc.set.Finished(ctx, cc.hookRun(rc), cronOutcome(now.Status, infra))
}

// buildCronInput assembles the loop's input for a scheduled run.
func (a *AgentsApp) buildCronInput(ctx context.Context, rc *runCtx, cc *cronCtx, modelID string) (agent.RunInput, error) {
	policy, err := models.ParseConfigPolicy(rc.job.Config)
	if err != nil {
		return agent.RunInput{}, fmt.Errorf("parsing run policy: %w", err)
	}
	if policy == nil || policy.AllowedTools == nil {
		return agent.RunInput{}, errors.New("run has no tool policy")
	}
	slack, err := a.slackFor(ctx, rc.tenant)
	if err != nil {
		return agent.RunInput{}, fmt.Errorf("building slack client: %w", err)
	}
	slack = asAgent(slack, rc.agent)
	_, roleNames, err := agentRoles(ctx, a.pool, rc.tenant.ID, rc.user.ID)
	if err != nil {
		return agent.RunInput{}, err
	}
	// What this run may not reach is decided again here from the run
	// itself, not only read back from the policy stored on its job row:
	// a run about one person, or one with nobody to ask, has no tool
	// that leaves Kit whatever that row has come to say.
	if cc.cfg.NoExternal || rc.run.OnBehalfOf != nil || len(roleNames) == 0 {
		allowed := withoutExternal(*policy.AllowedTools)
		policy.AllowedTools = &allowed
	}
	job := &agent.JobContext{
		ID: rc.job.ID, Label: rc.agent.Name, SkipTaskPrompt: true, Policy: policy,
		GateResumeOnSkip: true, SubjectUserID: rc.run.OnBehalfOf,
	}
	if rc.run.OnBehalfOf == nil {
		// Cards go to the agent's own teams. A run about one person
		// names no role: its cards go to that person alone (cards app).
		job.GateRoleScopes = roleNames
	}
	in := agent.RunInput{
		Slack: slack, Tenant: rc.tenant, User: rc.user, Session: rc.session,
		Channel: cc.cfg.OriginChannel, UserText: a.cronUserText(ctx, rc, cc), Job: job,
		SystemSuffix:  a.cronSystemSuffix(ctx, rc, cc, roleNames),
		Model:         modelID,
		MaxIterations: rc.agent.MaxTurnsPerRun,
		TerminalOnly:  []string{toolFinishTaskRun},
		StopOnHalt:    true,
		ThreadReply:   cc.cfg.canReply(),
		OnlyTools:     *policy.AllowedTools,
		LimitPrompt:   mustRender("user_agent_limit.tmpl", map[string]any{"MaxTurns": rc.agent.MaxTurnsPerRun}),
	}
	if cc.cfg.canReply() {
		in.Responder = &channelResponder{slack: slack, channel: cc.cfg.OriginChannel}
	}
	return in, nil
}

func (a *AgentsApp) cronSystemSuffix(ctx context.Context, rc *runCtx, cc *cronCtx, roleNames []string) string {
	roles := strings.Join(roleNames, ", ")
	if roles == "" {
		roles = models.RoleMember
	}
	return mustRender("system_agent_cron.tmpl", map[string]any{
		"Name":       rc.agent.Name,
		"Charter":    rc.agent.Description,
		"Roles":      roles,
		"CanReply":   cc.cfg.canReply(),
		"HasSubject": rc.run.OnBehalfOf != nil,
		"NoExternal": cc.cfg.NoExternal,
		"Files":      a.svc.filesPrompt(ctx, rc.run),
		"Scripts":    a.svc.scriptsPrompt(ctx, rc.run),
	})
}

func (a *AgentsApp) cronUserText(ctx context.Context, rc *runCtx, cc *cronCtx) string {
	if rc.recovery != nil {
		return recoveredText(rc.recovery)
	}
	if rc.resumed {
		return mustRender("user_agent_resume.tmpl", map[string]any{"Since": ""})
	}
	return mustRender("user_agent_cron.tmpl", map[string]any{
		"Schedule":     cc.name,
		"Instructions": cc.schedule.Instructions,
		"Subject":      a.userName(ctx, rc.tenant.ID, rc.run.OnBehalfOf),
		"Brief":        cc.brief,
	})
}

// channelResponder is where a scheduled run's reply_in_thread goes: the
// agent's home channel, the first post starting a thread the rest of the
// run continues. Like runResponder it never keys the run's session to a
// real Slack thread.
type channelResponder struct {
	slack   *kitslack.Client
	channel string

	mu     sync.Mutex
	thread string
}

var _ tools.Responder = (*channelResponder)(nil)

func (r *channelResponder) Send(ctx context.Context, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.thread != "" {
		return r.slack.PostMessage(ctx, r.channel, r.thread, text)
	}
	ts, err := r.slack.PostMessageReturningTS(ctx, r.channel, "", text)
	if err != nil {
		return err
	}
	r.thread = ts
	return nil
}
