package task

// Code triggers: how an app's own sync opens work for a named agent
// (docs/agent-swarm.md, section 8). A person hands an agent work by
// assigning it a task; an app does the same thing here, with a key that
// makes it safe to call on every sync.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// AgentTask is a task an app opens for an agent from its own code.
type AgentTask struct {
	TenantID uuid.UUID
	// App names the app that is asking, for the task's log.
	App string
	// AgentUserID is the agent to assign. The app reads it from its own
	// settings: which agent does an app's work is an admin's choice.
	AgentUserID uuid.UUID
	// RoleName is the role that owns the task. The agent must have been
	// given that role, exactly as it must for a person to assign it one.
	RoleName string
	// RoleID names the role by id instead, for a caller that holds it
	// already (a trigger binding). It wins over RoleName.
	RoleID uuid.UUID

	Title       string
	Description string
	Priority    string
	DueDate     *time.Time

	// DedupKey is required. It matches across every status, so a task
	// that was finished or cancelled is not opened again; a condition
	// that recurs puts its period in the key ("promo:<event>:<channel>:<step>").
	DedupKey string

	// Subject is the person the work is about, if it is about one: every
	// run on the task then has that person as its subject, which is what
	// opens the agent's memory about them and their own integrations.
	// This is the only place a task's subject is ever set, and it is
	// reachable from Go only: no tool or MCP call carries one.
	Subject *uuid.UUID

	// BindingID is the trigger binding that is opening the task, kept on
	// it so the end of a run reaches the binding's kind (Settled).
	BindingID *uuid.UUID
	// UntrustedInput marks the task as coming from a kind that reads input
	// anyone can write; it stays on the task for the run-start guard.
	UntrustedInput bool
	// SubjectRole puts the task in the Subject's own single role instead
	// of the role given, as CreateForSubject does. The agent must work in
	// that role. With none to pick, nothing is opened (Skipped says why).
	SubjectRole bool
}

// AgentTaskResult says what OpenForAgent did.
type AgentTaskResult struct {
	// Task is the task opened, or the one already there for this key.
	Task *Task
	// Existed is true when the key matched an earlier task: nothing was
	// written and no run was queued.
	Existed bool
	// Skipped says why nothing was opened: there is no such agent, it is
	// disabled, or it does not work in the role. Not an error: the app
	// carries on as it would with no agent configured.
	Skipped string
}

// OpenForAgent opens one task assigned to an agent and queues its run,
// unless a task with the same DedupKey already exists. The task is
// written by the system, on the app's behalf, and passes the checks a
// person's assignment would: the agent has to exist, be enabled and work
// in the task's role.
func (s *TaskService) OpenForAgent(ctx context.Context, in AgentTask) (AgentTaskResult, error) {
	if strings.TrimSpace(in.DedupKey) == "" {
		return AgentTaskResult{}, errors.New("a code trigger needs a dedup key")
	}
	if strings.TrimSpace(in.Title) == "" || (strings.TrimSpace(in.RoleName) == "" && in.RoleID == uuid.Nil) {
		return AgentTaskResult{}, errors.New("a code trigger needs a title and a role")
	}
	if OnAgentWork.CheckCode == nil || OnAgentWork.CodeWake == nil {
		return AgentTaskResult{Skipped: "agents are not available"}, nil
	}
	roleID := in.RoleID
	var err error
	if in.SubjectRole && in.Subject != nil {
		roleID, err = s.subjectRoleID(ctx, in.TenantID, *in.Subject)
		if errors.Is(err, ErrSubjectHasNoRole) {
			return AgentTaskResult{Skipped: "that person has no single role to own the task"}, nil
		}
	} else if roleID == uuid.Nil {
		roleID, err = services.ResolveRoleID(ctx, s.pool, in.TenantID, in.RoleName)
	}
	if errors.Is(err, services.ErrNotFound) {
		return AgentTaskResult{Skipped: fmt.Sprintf("there is no %q role", in.RoleName)}, nil
	}
	if err != nil {
		return AgentTaskResult{}, err
	}
	skip, err := OnAgentWork.CheckCode(ctx, in.TenantID, in.AgentUserID, roleID)
	if err != nil || skip != "" {
		return AgentTaskResult{Skipped: skip}, err
	}
	scopeID, err := models.GetOrCreateScope(ctx, s.pool, in.TenantID, &roleID, nil)
	if err != nil {
		return AgentTaskResult{}, fmt.Errorf("resolving task scope: %w", err)
	}
	system := &services.Caller{Kind: services.CallerSystem, TenantID: in.TenantID}
	t, err := newTask(system, CreateInput{
		Title: in.Title, Description: in.Description, Priority: in.Priority,
		DueDate: in.DueDate, AssigneeUserID: &in.AgentUserID, DedupKey: in.DedupKey,
	}, scopeID)
	if err != nil {
		return AgentTaskResult{}, err
	}
	t.OnBehalfOf = in.Subject
	t.TriggerBindingID = in.BindingID
	t.UntrustedInput = in.UntrustedInput
	existed, err := createTask(ctx, s.pool, t)
	if err != nil {
		return AgentTaskResult{}, fmt.Errorf("creating task: %w", err)
	}
	if existed {
		return AgentTaskResult{Task: t, Existed: true}, nil
	}
	_ = appendEvent(ctx, s.pool, in.TenantID, t.ID, nil, "comment",
		"Opened by Kit for the "+in.App+" app", "", "")
	if err := OnAgentWork.CodeWake(ctx, t); err != nil {
		return AgentTaskResult{Task: t}, fmt.Errorf("queuing the agent's run: %w", err)
	}
	return AgentTaskResult{Task: t}, nil
}

// subjectRoleID is the one role that owns a person's tasks: their primary
// role, or their only one.
func (s *TaskService) subjectRoleID(ctx context.Context, tenantID, subject uuid.UUID) (uuid.UUID, error) {
	person, err := s.subjectCaller(ctx, tenantID, subject)
	if err != nil {
		return uuid.Nil, err
	}
	primary, err := models.GetUserPrimaryRoleID(ctx, s.pool, tenantID, subject)
	if err != nil {
		return uuid.Nil, fmt.Errorf("looking up primary role: %w", err)
	}
	switch {
	case primary != nil:
		return *primary, nil
	case len(person.RoleIDs) == 1:
		return person.RoleIDs[0], nil
	}
	return uuid.Nil, ErrSubjectHasNoRole
}
