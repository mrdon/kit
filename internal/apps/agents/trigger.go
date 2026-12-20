package agents

// Code triggers: the agents half of task.OpenForAgent. An app's sync
// opens a task for an agent; these two hooks decide whether it may and
// queue the run.

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/task"
)

// checkCodeTrigger is task.OnAgentWork.CheckCode. It makes the checks
// checkAssign makes of the agent when a person assigns it a task: it has
// to exist, be enabled, and have been given the role that owns the task.
// The implicit member role does not count, as it does not for a person
// sharing a role with the agent: nobody decided that about this agent.
// A refusal comes back as the reason to skip, not as an error.
func (s *AgentService) checkCodeTrigger(ctx context.Context, tenantID, agentID, roleID uuid.UUID) (string, error) {
	a, err := getAgent(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return "", err
	}
	switch {
	case a == nil || a.DeletedAt != nil:
		return "the agent no longer exists", nil
	case !a.Enabled:
		return a.Name + " is disabled", nil
	}
	if roleID == uuid.Nil {
		return "", nil // a personal task: the person's opt-in stands in for a role
	}
	explicit, _, err := agentRoles(ctx, s.pool, tenantID, a.UserID)
	if err != nil {
		return "", err
	}
	if !slices.Contains(explicit, roleID) {
		return a.Name + " does not work in the role that would own the task", nil
	}
	return "", nil
}

// codeWake is task.OnAgentWork.CodeWake: queue the run for a task an
// app's code just opened. Nobody asked for it, so the run has no
// requester; its subject, if any, is the one the app put on the task.
func (s *AgentService) codeWake(ctx context.Context, t *task.Task) error {
	if t.AssigneeUserID == nil {
		return nil
	}
	_, err := s.Enqueue(ctx, *t.AssigneeUserID, t, TriggerCode, nil)
	return err
}
