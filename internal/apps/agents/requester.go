package agents

// Who asked for a run's work, for the tools that show admin-only data
// (ToolMeta.AgentByGrant): see services.CheckAgentByGrant.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// recordRequester notes who gave a task to its agent: the creator when the
// task was made with the agent as assignee, otherwise whoever assigned it
// last. A non-person caller (code) records nothing.
func (s *AgentService) recordRequester(ctx context.Context, tenantID, taskID, userID uuid.UUID) error {
	if userID == uuid.Nil {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO agent_task_requesters (tenant_id, task_id, user_id) VALUES ($1, $2, $3)
		ON CONFLICT (tenant_id, task_id) DO UPDATE SET user_id = EXCLUDED.user_id, set_at = now()`,
		tenantID, taskID, userID)
	if err != nil {
		return fmt.Errorf("recording who assigned the task: %w", err)
	}
	return nil
}

// noteVoice records whose words the agent's work now rests on: the person
// who assigned, commented on, reopened or edited the task. The last voice
// wins, so an admin's later comment restores the admin. Another agent's
// voice fails closed: the requester becomes that agent, who is never an
// admin, until an admin speaks on the task again. The task's own agent and
// Kit itself (no person behind the event: an app opening a task, a trigger,
// a wake-date reopen) change nothing, or a run would lose its admin by
// writing its own progress comment.
func (s *AgentService) noteVoice(ctx context.Context, t *task.Task, c *services.Caller) {
	if t.AssigneeUserID == nil || c.UserID == uuid.Nil || c.UserID == *t.AssigneeUserID {
		return
	}
	if a, err := getAgent(ctx, s.pool, t.TenantID, *t.AssigneeUserID); err != nil || a == nil {
		return
	}
	if err := s.recordRequester(ctx, t.TenantID, t.ID, c.UserID); err != nil {
		slog.Error("recording the task's requester", "task_id", t.ID, "error", err)
	}
}

// taskRequester is who the run's task was asked for by: the last person to
// assign it, else for a trigger-opened task the person who last edited its binding (else created it).
func (s *AgentService) taskRequester(ctx context.Context, tenantID, taskID uuid.UUID) (uuid.UUID, error) {
	var id *uuid.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(
			(SELECT r.user_id FROM agent_task_requesters r WHERE r.tenant_id = $1 AND r.task_id = $2),
			(SELECT COALESCE(b.last_edited_by, b.created_by) FROM app_tasks t JOIN trigger_bindings b
			   ON b.tenant_id = t.tenant_id AND b.id = t.trigger_binding_id
			 WHERE t.tenant_id = $1 AND t.id = $2))`, tenantID, taskID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && id == nil) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("finding who asked for the task: %w", err)
	}
	return *id, nil
}

// checkRequesterAdmin is services.AgentRequesterCheck. Subject runs and
// runs with no task are refused outright; otherwise the requester must
// hold the admin role now, so an admin who lost it no longer counts.
func (s *AgentService) checkRequesterAdmin(ctx context.Context, c *services.Caller) error {
	if c.SubjectUserID != nil || c.RunTaskID == nil {
		return services.ErrAgentRequesterNotAdmin
	}
	var subject *uuid.UUID
	if err := s.pool.QueryRow(ctx,
		`SELECT on_behalf_of FROM app_tasks WHERE tenant_id = $1 AND id = $2`,
		c.TenantID, *c.RunTaskID).Scan(&subject); err != nil || subject != nil {
		return services.ErrAgentRequesterNotAdmin
	}
	who, err := s.taskRequester(ctx, c.TenantID, *c.RunTaskID)
	if err != nil {
		return err
	}
	if who == uuid.Nil {
		return services.ErrAgentRequesterNotAdmin
	}
	u, err := models.GetUserByID(ctx, s.pool, c.TenantID, who)
	if err != nil || u == nil || u.IsAgent {
		return services.ErrAgentRequesterNotAdmin
	}
	names, err := models.GetUserRoleNames(ctx, s.pool, c.TenantID, who)
	if err != nil {
		return fmt.Errorf("checking the requester's roles: %w", err)
	}
	if !slices.Contains(names, models.RoleAdmin) {
		return services.ErrAgentRequesterNotAdmin
	}
	return nil
}
