package task

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// AgentWorkKind says what happened to a task that a named agent may care
// about (docs/agent-swarm.md).
type AgentWorkKind string

const (
	// AgentWorkAssigned: the task's assignee became an agent.
	AgentWorkAssigned AgentWorkKind = "assigned"
	// AgentWorkComment: someone other than the assignee commented.
	AgentWorkComment AgentWorkKind = "comment"
	// AgentWorkClosed: the task went to done or cancelled.
	AgentWorkClosed AgentWorkKind = "closed"
	// AgentWorkReopened: someone other than the assignee put a blocked or
	// closed task back into play (open or in progress).
	AgentWorkReopened AgentWorkKind = "reopened"
	// AgentWorkEdited: someone other than the assignee changed the task's
	// title, description or role. It starts no run; the agents app uses it
	// to note whose words the work now rests on.
	AgentWorkEdited AgentWorkKind = "edited"
)

// AgentWork is one such event. Task is the row after the change.
type AgentWork struct {
	Kind   AgentWorkKind
	Caller *services.Caller
	Task   *Task
}

// AgentWorkHooks is how the agents app hears about tasks. It is a pair of
// package-level funcs rather than an import because the agents app imports
// this package (to comment on and close tasks), so the dependency can only
// point one way.
type AgentWorkHooks struct {
	// CheckAssign is asked before a task is assigned to assigneeID. It
	// returns isAgent=false for a person, and an error when the assignee
	// is an agent the caller may not give this task to. The error text is
	// shown to the caller. taskOwner resolves who owns the task: its role, or
	// for a personal task no role and the person it is about;
	// it is called only once the assignee is known to be an agent, so a
	// person-to-person reassign never depends on the task's scope being a
	// role scope.
	CheckAssign func(ctx context.Context, c *services.Caller, taskOwner func() (roleID, userID uuid.UUID, err error), assigneeID uuid.UUID) (isAgent bool, err error)
	// Notify is told after the change has been written. It must not fail
	// the caller's request: whatever goes wrong is the hook's to record.
	Notify func(ctx context.Context, ev AgentWork)
	// CheckCode and CodeWake are the two halves of OpenForAgent (see
	// agent_trigger.go): whether an app's own code may open a task in
	// this role for this agent, and the run to queue once it has.
	CheckCode func(ctx context.Context, tenantID, agentID, roleID uuid.UUID) (skip string, err error)
	CodeWake  func(ctx context.Context, t *Task) error
}

// OnAgentWork is installed by the agents app at Init. The zero value (no
// agents app, most tests) makes every task behave as it always has.
var OnAgentWork AgentWorkHooks

// checkAgentAssign runs the assignment check when the assignee is changing
// to someone else. A caller assigning a task to themself (an agent picking
// up work by setting in_progress) is never a wake.
func checkAgentAssign(ctx context.Context, c *services.Caller, scopeID uuid.UUID, current, next *uuid.UUID) (bool, error) {
	if next == nil || OnAgentWork.CheckAssign == nil {
		return false, nil
	}
	if (current != nil && *current == *next) || *next == c.UserID {
		return false, nil
	}
	return OnAgentWork.CheckAssign(ctx, c, func() (uuid.UUID, uuid.UUID, error) {
		return ScopeOwner(ctx, c.TenantID, scopeID)
	}, *next)
}

func notifyAgentWork(ctx context.Context, kind AgentWorkKind, c *services.Caller, t *Task) {
	if OnAgentWork.Notify == nil {
		return
	}
	OnAgentWork.Notify(ctx, AgentWork{Kind: kind, Caller: c, Task: t})
}

// notifyAgentsOfUpdate fires the hooks an Update can trigger: a new agent
// assignee, and a task that just closed.
func notifyAgentsOfUpdate(ctx context.Context, c *services.Caller, before, after *Task, toAgent bool) {
	switch {
	case toAgent:
		notifyAgentWork(ctx, AgentWorkAssigned, c, after)
	case wasParked(before.Status) && !wasParked(after.Status) &&
		after.AssigneeUserID != nil && *after.AssigneeUserID != c.UserID:
		// Unblocking a task is how a person says "carry on" without
		// writing a comment. Not when the assignee did it themself.
		notifyAgentWork(ctx, AgentWorkReopened, c, after)
	}
	if !toAgent && after.AssigneeUserID != nil && *after.AssigneeUserID != c.UserID &&
		(before.Title != after.Title || before.Description != after.Description || before.ScopeID != after.ScopeID) {
		notifyAgentWork(ctx, AgentWorkEdited, c, after)
	}
	if isClosed(after.Status) && !isClosed(before.Status) {
		notifyAgentWork(ctx, AgentWorkClosed, c, after)
	}
}

func isClosed(status string) bool { return status == "done" || status == "cancelled" }

// wasParked reports a status nobody is expected to be working from.
func wasParked(status string) bool { return status == "blocked" || isClosed(status) }

// checkUpdateAssign runs the assignment check for an update: for a new
// assignee, in the role the task will be in afterwards; and for an
// assignee who is staying while the task moves to another role, because
// an agent must hold the role of every task on its desk.
func checkUpdateAssign(ctx context.Context, pool *pgxpool.Pool, c *services.Caller, t *Task, u UpdateInput, newScope *uuid.UUID) (toAgent bool, err error) {
	scope := t.ScopeID
	if newScope != nil {
		scope = *newScope
	}
	toAgent, err = checkAgentAssign(ctx, c, scope, t.AssigneeUserID, u.NewAssigneeUserID)
	if err != nil {
		return toAgent, err
	}
	if err := checkPersonalUpdate(ctx, pool, c, t, u, newScope, toAgent); err != nil {
		return false, err
	}
	if scope == t.ScopeID {
		return toAgent, err
	}
	staying := u.NewAssigneeUserID == nil && !u.ClearAssignee && t.AssigneeUserID != nil
	if !staying || OnAgentWork.CheckAssign == nil {
		return toAgent, nil
	}
	_, err = OnAgentWork.CheckAssign(ctx, c, func() (uuid.UUID, uuid.UUID, error) {
		return ScopeOwner(ctx, c.TenantID, scope)
	}, *t.AssigneeUserID)
	return false, err
}

// AddCommentAnswering writes a comment by c without checking that c can
// see the task. It is for a person answering a card an agent drafted about
// this task: the card's own scope is what let them answer, and an admin
// outside the task's role may be the one who did. The normal wake rules
// apply.
func (s *TaskService) AddCommentAnswering(ctx context.Context, c *services.Caller, taskID uuid.UUID, content string) error {
	t, err := s.GetUnscoped(ctx, c.TenantID, taskID)
	if err != nil {
		return err
	}
	return s.addComment(ctx, c, t, content)
}

// IsClosed reports whether a task status is terminal (done or cancelled).
func IsClosed(status string) bool { return isClosed(status) }

// ScopeRoleID returns the role that owns a task scope. A personal task's
// scope belongs to a person, not a role: that gives uuid.Nil with no error,
// and callers treat it as "no role to check". A tenant-wide scope is an
// error: no task has one.
func ScopeRoleID(ctx context.Context, tenantID, scopeID uuid.UUID) (uuid.UUID, error) {
	role, _, err := ScopeOwner(ctx, tenantID, scopeID)
	return role, err
}

// ScopeOwner is who owns a task scope: its role, or for a personal task
// no role and the person it is about.
func ScopeOwner(ctx context.Context, tenantID, scopeID uuid.UUID) (roleID, userID uuid.UUID, err error) {
	if instance == nil || instance.svc == nil {
		return uuid.Nil, uuid.Nil, errors.New("task app not initialised")
	}
	row, err := getScopeRow(ctx, instance.svc.pool, tenantID, scopeID)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if row.RoleID == nil && row.UserID != nil {
		return uuid.Nil, *row.UserID, nil
	}
	if row.RoleID == nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("task scope %s is not a role scope", scopeID)
	}
	return *row.RoleID, uuid.Nil, nil
}

// Service returns the app's TaskService, for apps that act on tasks
// through the same authorization everyone else goes through.
func Service() *TaskService {
	if instance == nil {
		return nil
	}
	return instance.svc
}

// GetUnscoped loads a task by id with no caller check. For trusted
// internal paths that already hold the task's id from their own rows (an
// agent run's task_id); never hand its result to a user-facing surface
// without checking access.
func (s *TaskService) GetUnscoped(ctx context.Context, tenantID, taskID uuid.UUID) (*Task, error) {
	t, err := getTask(ctx, s.pool, tenantID, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, services.ErrNotFound
	}
	return t, err
}

// History returns a task's activity log, oldest first, if the caller can
// read the task. An agent's run reads the whole log: it is the memory
// between runs.
func (s *TaskService) History(ctx context.Context, c *services.Caller, taskID uuid.UUID, limit int) ([]TaskEvent, error) {
	t, err := s.GetUnscoped(ctx, c.TenantID, taskID)
	if err != nil {
		return nil, err
	}
	if !s.canRead(ctx, c, t) {
		return nil, services.ErrNotFound
	}
	events, err := getRecentEvents(ctx, s.pool, c.TenantID, taskID, limit)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	return events, nil
}

// RoleName returns the name of the role that owns a task, or "" for a
// personal task.
func (s *TaskService) RoleName(ctx context.Context, t *Task) (string, error) {
	roleID, err := ScopeRoleID(ctx, t.TenantID, t.ScopeID)
	if err != nil || roleID == uuid.Nil {
		return "", err // a personal task has no role
	}
	var name string
	err = s.pool.QueryRow(ctx,
		`SELECT name FROM roles WHERE tenant_id = $1 AND id = $2`, t.TenantID, roleID,
	).Scan(&name)
	if err != nil {
		return "", fmt.Errorf("loading task role: %w", err)
	}
	return name, nil
}

// OriginThread returns the Slack thread a task is being created from, and
// the message in it that asked, so an agent later assigned the task can
// reply where the work was asked for and mark that message with its
// progress. Only a live Slack conversation has one: a scheduled job's
// session channel is not a thread anyone asked in, and the web chat has no
// Slack thread at all.
func OriginThread(ec *tools.ExecContext) (channel, threadTS, messageTS string) {
	if ec.Session == nil || ec.Session.BotInitiated || ec.TaskID != nil {
		return "", "", ""
	}
	if ec.Channel == "" || ec.ThreadTS == "" || strings.HasPrefix(ec.Channel, "web:") {
		return "", "", ""
	}
	messageTS = ec.MessageTS
	if messageTS == "" {
		messageTS = ec.ThreadTS
	}
	return ec.Channel, ec.ThreadTS, messageTS
}

// ByOriginThread returns the tasks that were asked for in a Slack thread,
// oldest first, with no caller check: the agents app uses it to match a
// reply in that thread to the work it is about, and checks access itself
// before it writes anything.
func (s *TaskService) ByOriginThread(ctx context.Context, tenantID uuid.UUID, channel, threadTS string) ([]Task, error) {
	if channel == "" || threadTS == "" {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+taskColumns+` FROM app_tasks t
		WHERE t.tenant_id = $1 AND t.origin_slack_channel = $2 AND t.origin_slack_thread_ts = $3
		ORDER BY t.created_at, t.id`, tenantID, channel, threadTS)
	if err != nil {
		return nil, fmt.Errorf("finding tasks by slack thread: %w", err)
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning task: %w", err)
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// AdoptOriginThread records the Slack thread an agent started for a task
// that was not asked for in one, so its later runs reply in the same
// thread and a reply there reaches the task. A task that already has a
// thread keeps it.
func (s *TaskService) AdoptOriginThread(ctx context.Context, tenantID, taskID uuid.UUID, channel, threadTS string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE app_tasks SET origin_slack_channel = $3, origin_slack_thread_ts = $4
		WHERE tenant_id = $1 AND id = $2 AND origin_slack_thread_ts IS NULL`,
		tenantID, taskID, channel, threadTS)
	if err != nil {
		return fmt.Errorf("recording task's slack thread: %w", err)
	}
	return nil
}

// SlackSource is the source recorded on a comment that was written as a
// reply in a Slack thread.
func SlackSource(channel, messageTS string) string { return "slack:" + channel + "/" + messageTS }

// FromSlack reports whether a comment event was written as a Slack reply.
func (e *TaskEvent) FromSlack() bool {
	return e.EventType == "comment" && strings.HasPrefix(e.NewValue, "slack:")
}

// AddCommentVia is AddComment for a comment that arrived from somewhere
// other than a Kit surface. source says where; it is kept beside the
// comment (in the event's otherwise unused new_value), never in its text,
// so the person's words stay exactly what they wrote.
func (s *TaskService) AddCommentVia(ctx context.Context, c *services.Caller, taskID uuid.UUID, content, source string) error {
	t, err := getTask(ctx, s.pool, c.TenantID, taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return services.ErrNotFound
		}
		return err
	}
	if !s.canRead(ctx, c, t) {
		return services.ErrNotFound
	}
	if err := appendEvent(ctx, s.pool, c.TenantID, t.ID, &c.UserID, "comment", content, "", source); err != nil {
		return err
	}
	if t.AssigneeUserID != nil && *t.AssigneeUserID != c.UserID {
		notifyAgentWork(ctx, AgentWorkComment, c, t)
	}
	return nil
}

// CanComment reports whether c may comment on a task, without writing
// anything.
func (s *TaskService) CanComment(ctx context.Context, c *services.Caller, taskID uuid.UUID) bool {
	t, err := getTask(ctx, s.pool, c.TenantID, taskID)
	return err == nil && s.canRead(ctx, c, t)
}

// checkPersonalUpdate keeps a personal task personal: it stays in its
// person's scope, and goes only to that person or to an agent (whose access
// the person's opt-in allowed), never to someone who could not then read it.
func checkPersonalUpdate(ctx context.Context, pool *pgxpool.Pool, c *services.Caller, t *Task, u UpdateInput, newScope *uuid.UUID, toAgent bool) error {
	row, err := getScopeRow(ctx, pool, c.TenantID, t.ScopeID)
	if err != nil || row.UserID == nil {
		return err
	}
	if newScope != nil {
		return errors.New("a personal task can't be moved to a role")
	}
	if n := u.NewAssigneeUserID; n != nil && *n != *row.UserID && !toAgent {
		return errors.New("a personal task can only be given to its person or to an agent")
	}
	return nil
}
