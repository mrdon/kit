package agents

// Ending a run: the finish_task_run tool, and the comment-and-block the
// runner falls back to when a run ends any other way.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// Outcomes finish_task_run accepts.
const (
	OutcomeDone     = "done"
	OutcomeBlocked  = "blocked"
	OutcomeReassign = "reassign"
)

// blockedReasonMax bounds what is copied into the task's blocked_reason,
// which is a one-line field. The full text is in the comment.
const blockedReasonMax = 200

// FinishInput is what finish_task_run takes. Exactly one of RunID and
// JobID identifies the run: the agent surface knows its job, MCP is given
// the run id.
type FinishInput struct {
	RunID        *uuid.UUID
	JobID        *uuid.UUID
	Summary      string
	Outcome      string
	NextAssignee string
	// Files are notes for kept files the run made or changed.
	Files []FileNote
}

// FinishResult is what happened, for the tool's reply.
type FinishResult struct {
	Run     *Run
	Outcome string
	// Assignee is who the task went to, for a reassign.
	Assignee string
	// TaskProblem is set when the run was finished but the task could not
	// be moved as asked; the task was blocked instead.
	TaskProblem string
}

// FinishRun ends a live run: it marks the run completed, writes the
// summary as a comment on the task, then completes, blocks or reassigns
// the task. Reassigning to another agent is the handoff: it wakes that
// agent with this summary as the last thing in the log.
//
// The caller must be the run's own agent or an admin. Whoever calls, the
// comment and the task change are made as the agent, so the task's log
// reads the same either way and the agent's own summary never wakes it.
//
// Everything that can be refused is checked before the run is ended, so a
// refused call leaves the run live and the agent can try again.
func (s *AgentService) FinishRun(ctx context.Context, c *services.Caller, in FinishInput) (*FinishResult, error) {
	run, err := s.runToFinish(ctx, c, in)
	if err != nil {
		return nil, err
	}
	in.Summary = strings.TrimSpace(in.Summary)
	if in.Summary == "" {
		return nil, errors.New("summary is required: say what you did and what is left")
	}
	if in.Outcome != OutcomeDone && in.Outcome != OutcomeBlocked && in.Outcome != OutcomeReassign {
		return nil, fmt.Errorf("outcome must be %q, %q or %q", OutcomeDone, OutcomeBlocked, OutcomeReassign)
	}
	res := &FinishResult{Outcome: in.Outcome}
	agentCaller, t, nextID, err := s.prepareFinish(ctx, run, in, res)
	if err != nil {
		return nil, err
	}

	// Save the workspace's kept files while the run is still live, and
	// say in the summary which new ones were left without a note.
	in.Summary += s.keepFilesAtFinish(ctx, run, in.Files)

	// End the run before touching the task. Closing the task and handing
	// it to another agent both look at this task's live runs, and this
	// one must not be among them.
	ended, err := endRun(ctx, s.pool, run.TenantID, run.ID, StatusCompleted, in.Summary, "")
	if err != nil {
		return nil, err
	}
	if !ended {
		return nil, errors.New("this run has already finished")
	}
	res.Run, _ = getRun(ctx, s.pool, run.TenantID, run.ID)
	if t == nil {
		return res, nil // a run with no task keeps its summary on the run
	}
	if err := s.applyOutcome(ctx, agentCaller, t, in, nextID); err != nil {
		res.TaskProblem = err.Error()
		slog.Error("agent finish: moving task", "run_id", run.ID, "task_id", t.ID, "error", err)
		s.noteAndBlock(ctx, run.TenantID, run.AgentUserID, t.ID,
			"The run finished but the task could not be updated as asked: "+err.Error(),
			"Agent could not update the task")
	}
	// Someone commented (or the task changed hands) while this run was
	// working and it may never have seen it: run again if the task is
	// still open on an agent's desk.
	s.followUp(ctx, run)
	// An agent's own call is inside its run, which reflects the outcome
	// in Slack when the stretch ends. An admin ending a run is not.
	if !c.AgentUser {
		s.reflectOutcomeDetached(ctx, run.TenantID, t.ID)
	}
	return res, nil
}

// runToFinish loads the run and checks the caller may end it.
func (s *AgentService) runToFinish(ctx context.Context, c *services.Caller, in FinishInput) (*Run, error) {
	if c == nil {
		return nil, services.ErrForbidden
	}
	var run *Run
	var err error
	switch {
	case in.RunID != nil:
		run, err = getRun(ctx, s.pool, c.TenantID, *in.RunID)
	case in.JobID != nil:
		run, err = getRunByJob(ctx, s.pool, c.TenantID, *in.JobID)
	default:
		return nil, errors.New("run_id is required outside an agent run")
	}
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, errors.New("no agent run found; finish_task_run only works for an agent's run")
	}
	isOwnRun := c.AgentUser && c.UserID == run.AgentUserID
	if !isOwnRun && (!c.IsAdmin || c.AgentUser) {
		return nil, services.ErrForbidden
	}
	if !run.IsLive() {
		return nil, errors.New("this run has already finished")
	}
	return run, nil
}

// prepareFinish loads what the outcome needs and refuses a reassign that
// would not be allowed, before anything is written.
func (s *AgentService) prepareFinish(ctx context.Context, run *Run, in FinishInput, res *FinishResult) (*services.Caller, *task.Task, *uuid.UUID, error) {
	if run.TaskID == nil {
		return nil, nil, nil, nil
	}
	agentCaller, err := s.agentCaller(ctx, run.TenantID, run.AgentUserID)
	if err != nil {
		return nil, nil, nil, err
	}
	t, err := task.Service().GetUnscoped(ctx, run.TenantID, *run.TaskID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("loading task: %w", err)
	}
	if in.Outcome != OutcomeReassign {
		return agentCaller, t, nil, nil
	}
	if strings.TrimSpace(in.NextAssignee) == "" {
		return nil, nil, nil, errors.New("next_assignee is required when outcome is reassign")
	}
	nextID, msg := task.Service().ResolveAssignee(ctx, agentCaller, in.NextAssignee)
	if msg != "" {
		return nil, nil, nil, errors.New(msg)
	}
	if *nextID == run.AgentUserID {
		return nil, nil, nil, errors.New("you can't reassign the task to yourself; use outcome blocked or done")
	}
	taskOwner := func() (uuid.UUID, uuid.UUID, error) { return task.ScopeOwner(ctx, run.TenantID, t.ScopeID) }
	if _, err := s.checkAssign(ctx, agentCaller, taskOwner, *nextID); err != nil {
		return nil, nil, nil, err
	}
	if u, _ := models.GetUserByID(ctx, s.pool, run.TenantID, *nextID); u != nil && u.DisplayName != nil {
		res.Assignee = *u.DisplayName
	}
	return agentCaller, t, nextID, nil
}

// applyOutcome writes the summary comment and moves the task.
func (s *AgentService) applyOutcome(ctx context.Context, c *services.Caller, t *task.Task, in FinishInput, nextID *uuid.UUID) error {
	ts := task.Service()
	if err := ts.AddComment(ctx, c, t.ID, in.Summary); err != nil {
		return fmt.Errorf("adding summary comment: %w", err)
	}
	if task.IsClosed(t.Status) {
		return nil // someone closed it while the agent worked; leave it closed
	}
	var u task.UpdateInput
	switch in.Outcome {
	case OutcomeDone:
		done := "done"
		u.Status = &done
	case OutcomeBlocked:
		blocked, reason := "blocked", oneLine(in.Summary, blockedReasonMax)
		u.Status, u.BlockedReason = &blocked, &reason
	case OutcomeReassign:
		u.NewAssigneeUserID = nextID
		if t.Status == "blocked" {
			// It was blocked on the agent; it is the next person's now.
			open := "open"
			u.Status = &open
		}
	}
	if _, err := ts.Update(ctx, c, t.ID, u); err != nil {
		return fmt.Errorf("updating task: %w", err)
	}
	return nil
}

// noteAndBlock is the fallback for a run that did not end through
// finish_task_run: a comment saying what happened, and the task blocked so
// it shows up for a person. Written as the agent. Best effort: a failure
// is logged, since the caller is already handling a failure.
func (s *AgentService) noteAndBlock(ctx context.Context, tenantID, agentID, taskID uuid.UUID, comment, reason string) {
	c, err := s.agentCaller(ctx, tenantID, agentID)
	if err != nil {
		slog.Error("agent fallback: building caller", "task_id", taskID, "error", err)
		return
	}
	ts := task.Service()
	t, err := ts.GetUnscoped(ctx, tenantID, taskID)
	if err != nil {
		slog.Error("agent fallback: loading task", "task_id", taskID, "error", err)
		return
	}
	if err := ts.AddComment(ctx, c, taskID, comment); err != nil {
		slog.Error("agent fallback: commenting", "task_id", taskID, "error", err)
	}
	if task.IsClosed(t.Status) {
		return
	}
	blocked, r := "blocked", oneLine(reason, blockedReasonMax)
	if _, err := ts.Update(ctx, c, taskID, task.UpdateInput{Status: &blocked, BlockedReason: &r}); err != nil {
		slog.Error("agent fallback: blocking task", "task_id", taskID, "error", err)
	}
}

// agentCaller builds the caller an agent acts as outside the agent loop:
// its own users row and roles, never admin.
func (s *AgentService) agentCaller(ctx context.Context, tenantID, agentID uuid.UUID) (*services.Caller, error) {
	tenant, err := models.GetTenantByID(ctx, s.pool, tenantID)
	if err != nil || tenant == nil {
		return nil, fmt.Errorf("loading tenant: %w", errors.Join(err, services.ErrNotFound))
	}
	user, err := models.GetUserByID(ctx, s.pool, tenantID, agentID)
	if err != nil || user == nil {
		return nil, fmt.Errorf("loading agent user: %w", errors.Join(err, services.ErrNotFound))
	}
	if !user.IsAgent {
		return nil, fmt.Errorf("user %s is not an agent", agentID)
	}
	cr, err := s.roles.ResolveCallerRoles(ctx, tenant, user.ID)
	if err != nil {
		return nil, fmt.Errorf("resolving agent roles: %w", err)
	}
	return services.NewUserCaller(tenant, user, cr), nil
}

// oneLine flattens text to a single line of at most max runes.
func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > limit {
		return string(r[:limit-1]) + "…"
	}
	return s
}
