package task

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// TaskService handles task operations with authorization.
type TaskService struct {
	pool *pgxpool.Pool
	// app is the owning TaskApp; used to reach Configure-wired
	// dependencies (llm) at call time. May be nil in tests that
	// construct a service via NewService(pool).
	app *TaskApp
}

// ErrInvalidRole is returned when a task is created/updated with a role name
// that does not exist in the tenant's roles table.
var ErrInvalidRole = errors.New("role does not exist")

// ErrPrimaryRoleNotSet is returned when the resolver can't pick a default
// role for the caller — they hold multiple roles and no primary is set.
// The agent surfaces this as "set a primary role or pass role_scope".
var ErrPrimaryRoleNotSet = errors.New("primary role not set")

// ErrInvalidPriority is returned when a create/update carries a priority
// outside the storable set (Priorities). Validating here turns a DB CHECK
// violation into a clean 400 across every surface (console + agent + MCP).
var ErrInvalidPriority = errors.New("invalid priority")

// ErrDuplicateTask is returned by Create when the new task's DedupKey matches
// an existing task (any status, including cancelled). The existing task is
// returned alongside the error and no new row is created. Only the email-intake
// path sets a DedupKey, so hand/MCP/console creates never trigger this.
var ErrDuplicateTask = errors.New("task already exists for this source")

// NewService returns a TaskService bound to pool. Exported so builder-app
// bridges (and other external wiring) can construct a service without going
// through the app init path.
func NewService(pool *pgxpool.Pool) *TaskService {
	return &TaskService{pool: pool}
}

// CreateInput is the high-level shape callers (agent, MCP) supply for a new
// task. RoleName is optional (falls back to caller's primary role); assignee
// is orthogonal — anyone in the role can see and edit regardless.
type CreateInput struct {
	Title         string
	Description   string
	Status        string
	Priority      string
	BlockedReason string
	DueDate       *time.Time

	AssigneeUserID *uuid.UUID // optional; orthogonal to RoleName
	RoleName       string     // optional; resolver fills in caller's primary if empty

	// DedupKey, when non-empty, makes creation idempotent: a Create whose key
	// matches an existing task returns that task + ErrDuplicateTask instead of
	// inserting a duplicate. Set by the email-intake path (derived from the
	// source email); empty for hand/MCP/console creates.
	DedupKey string

	// OriginSlackChannel and OriginSlackThreadTS record the Slack thread
	// the work was asked in, so an agent assigned the task replies there.
	OriginSlackChannel  string
	OriginSlackThreadTS string
	// OriginSlackMessageTS is the message itself, for status reactions.
	OriginSlackMessageTS string
}

// UpdateInput mirrors CreateInput but is sparse — set only the fields you
// want to change.
type UpdateInput struct {
	Title         *string
	Description   *string
	Status        *string
	Priority      *string
	Category      *string
	BlockedReason *string
	DueDate       *time.Time
	ClearDueDate  bool
	SnoozedUntil  *time.Time
	ClearSnooze   bool

	NewAssigneeUserID *uuid.UUID // set/replace assignee
	ClearAssignee     bool       // unset assignee
	NewRoleName       *string    // re-scope to this role; "" or "none" rejected
}

// ResolveAssignee turns a flexible user reference (UUID, Slack user ID, or
// display-name fragment) into a kit user UUID.
func (s *TaskService) ResolveAssignee(ctx context.Context, c *services.Caller, ref string) (*uuid.UUID, string) {
	u, err := models.ResolveUserRef(ctx, s.pool, c.TenantID, ref)
	if err != nil {
		return nil, services.FormatUserRefError(ref, err)
	}
	if u == nil {
		return nil, services.FormatUserRefError(ref, services.ErrNotFound)
	}
	return &u.ID, ""
}

// newTask builds the row for Create, applying the status and priority
// defaults.
func newTask(c *services.Caller, in CreateInput, scopeID uuid.UUID) (*Task, error) {
	t := &Task{
		TenantID:       c.TenantID,
		Title:          in.Title,
		Description:    in.Description,
		Status:         in.Status,
		Priority:       in.Priority,
		BlockedReason:  in.BlockedReason,
		ScopeID:        scopeID,
		AssigneeUserID: in.AssigneeUserID,
		DueDate:        in.DueDate,
		DedupKey:       in.DedupKey,

		OriginSlackChannel:   in.OriginSlackChannel,
		OriginSlackThreadTS:  in.OriginSlackThreadTS,
		OriginSlackMessageTS: in.OriginSlackMessageTS,
	}
	if t.Status == "" {
		t.Status = "open"
	}
	if t.Priority == "" {
		t.Priority = DefaultPriority
	}
	if !ValidPriority(t.Priority) {
		return nil, fmt.Errorf("%q: %w", t.Priority, ErrInvalidPriority)
	}
	return t, nil
}

// Create creates a new task. Every task lives in a role; if RoleName is
// empty the resolver falls back to the caller's primary role (or their
// only role if they hold exactly one).
func (s *TaskService) Create(ctx context.Context, c *services.Caller, in CreateInput) (*Task, error) {
	scopeID, err := s.resolveTaskRole(ctx, c, in.RoleName)
	if err != nil {
		return nil, err
	}

	t, err := newTask(c, in, scopeID)
	if err != nil {
		return nil, err
	}
	toAgent, err := checkAgentAssign(ctx, c, scopeID, nil, in.AssigneeUserID)
	if err != nil {
		return nil, err
	}

	existed, err := createTask(ctx, s.pool, t)
	if err != nil {
		return nil, fmt.Errorf("creating task: %w", err)
	}
	if existed {
		// A task from this same source already exists (possibly cancelled).
		// Return it with a sentinel so the caller reports the dup rather than
		// treating it as new — and skip the create-time side effects below.
		return t, ErrDuplicateTask
	}

	_ = appendEvent(ctx, s.pool, c.TenantID, t.ID, &c.UserID, "comment", "Created task", "", "")
	if toAgent {
		notifyAgentWork(ctx, AgentWorkAssigned, c, t)
	}

	// Fire the resolution suggester asynchronously. Detached context
	// because the request context may cancel before Haiku finishes; the
	// goroutine has its own semaphore + logging. Caller/task passed by
	// value so a later mutation by the request path can't observe them.
	if s.app != nil && s.app.llm != nil {
		go runResolutionSuggester(s.pool, s.app.llm, *c, *t)
		go runCategorizer(s.pool, s.app.llm, *c, *t)
	}

	return t, nil
}

// resolveTaskRole turns an optional role name into a role-scope_id, falling
// back through user.primary_role_id and the caller's only role. Never
// returns a non-role scope. The user-level primary takes precedence over
// any tenant default — a person's tasks shouldn't get sucked into whatever
// the tenant's most-common role is.
func (s *TaskService) resolveTaskRole(ctx context.Context, c *services.Caller, roleName string) (uuid.UUID, error) {
	roleName = strings.TrimSpace(roleName)
	if roleName != "" && roleName != "none" {
		if !c.IsAdmin && !callerHasRole(c, roleName) {
			return uuid.Nil, services.ErrForbidden
		}
		roleID, err := services.ResolveRoleID(ctx, s.pool, c.TenantID, roleName)
		if err != nil {
			if errors.Is(err, services.ErrNotFound) {
				return uuid.Nil, fmt.Errorf("%q: %w", roleName, ErrInvalidRole)
			}
			return uuid.Nil, err
		}
		return models.GetOrCreateScope(ctx, s.pool, c.TenantID, &roleID, nil)
	}

	// Empty role name: fall back to user primary_role_id.
	primaryID, err := models.GetUserPrimaryRoleID(ctx, s.pool, c.TenantID, c.UserID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("looking up primary role: %w", err)
	}
	if primaryID != nil {
		return models.GetOrCreateScope(ctx, s.pool, c.TenantID, primaryID, nil)
	}

	// No primary set. If caller holds exactly one role, use it.
	if len(c.RoleIDs) == 1 {
		return models.GetOrCreateScope(ctx, s.pool, c.TenantID, &c.RoleIDs[0], nil)
	}

	// Multiple roles + no primary: agent must ask.
	return uuid.Nil, ErrPrimaryRoleNotSet
}

func callerHasRole(c *services.Caller, name string) bool {
	return slices.Contains(c.Roles, name)
}

// CategorizeUncategorized fires the async categorizer for every active,
// uncategorized task the caller can see, and returns how many were queued.
// Backfills tasks created before categorization existed, and re-tidies any
// that never got a label. No-op when no LLM is configured.
func (s *TaskService) CategorizeUncategorized(ctx context.Context, c *services.Caller) (int, error) {
	if s.app == nil || s.app.llm == nil {
		return 0, nil
	}
	tasks, err := s.List(ctx, c, TaskFilters{})
	if err != nil {
		return 0, err
	}
	queued := 0
	for i := range tasks {
		if strings.TrimSpace(tasks[i].Category) != "" {
			continue
		}
		go runCategorizer(s.pool, s.app.llm, *c, tasks[i])
		queued++
	}
	return queued, nil
}

// List returns tasks visible to the caller, with optional filters.
func (s *TaskService) List(ctx context.Context, c *services.Caller, f TaskFilters) ([]Task, error) {
	if c.IsAdmin {
		return listTasks(ctx, s.pool, c.TenantID, nil, nil, f)
	}
	return listTasks(ctx, s.pool, c.TenantID, &c.UserID, c.RoleIDs, f)
}

// Get returns a single task if the caller can read it.
func (s *TaskService) Get(ctx context.Context, c *services.Caller, taskID uuid.UUID) (*Task, []TaskEvent, error) {
	t, err := getTask(ctx, s.pool, c.TenantID, taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, services.ErrNotFound
		}
		return nil, nil, err
	}
	if !s.canRead(ctx, c, t) {
		return nil, nil, services.ErrNotFound // don't leak existence
	}
	events, err := getRecentEvents(ctx, s.pool, c.TenantID, taskID, 10)
	if err != nil {
		return nil, nil, err
	}
	return t, events, nil
}

// validateUpdate checks an update's inputs and resolves the new role
// scope, if the task is being moved to another role.
func (s *TaskService) validateUpdate(ctx context.Context, c *services.Caller, u UpdateInput) (*uuid.UUID, error) {
	// Re-scope to a different role if requested. "" / "none" are explicit
	// errors — every task must belong to a role.
	var newScope *uuid.UUID
	if u.NewRoleName != nil {
		name := strings.TrimSpace(*u.NewRoleName)
		if name == "" || name == "none" {
			return nil, errors.New("role_scope cannot be empty — every task must belong to a role")
		}
		sid, err := s.resolveTaskRole(ctx, c, name)
		if err != nil {
			return nil, err
		}
		newScope = &sid
	}

	if u.Status != nil && *u.Status == "blocked" {
		if u.BlockedReason == nil || *u.BlockedReason == "" {
			return nil, errors.New("blocked_reason is required when setting status to blocked")
		}
	}

	if u.Priority != nil && !ValidPriority(*u.Priority) {
		return nil, fmt.Errorf("%q: %w", *u.Priority, ErrInvalidPriority)
	}
	return newScope, nil
}

// Update updates a task. Checks both read and write access.
func (s *TaskService) Update(ctx context.Context, c *services.Caller, taskID uuid.UUID, u UpdateInput) (*Task, error) {
	t, err := s.loadForWrite(ctx, c, taskID)
	if err != nil {
		return nil, err
	}
	newScope, err := s.validateUpdate(ctx, c, u)
	if err != nil {
		return nil, err
	}

	// "I'm on it": claiming a task (status → in_progress) on an unassigned
	// task stamps the caller as assignee. Assignment isn't set up front in
	// this model — it happens by the act of starting, so others know to
	// leave the task alone. Only fills the gap: an explicit assignee in the
	// same call, or an existing one, wins.
	if u.Status != nil && *u.Status == "in_progress" &&
		t.AssigneeUserID == nil && u.NewAssigneeUserID == nil && !u.ClearAssignee {
		caller := c.UserID
		u.NewAssigneeUserID = &caller
	}

	toAgent, err := checkUpdateAssign(ctx, s.pool, c, t, u, newScope)
	if err != nil {
		return nil, err
	}

	s.appendUpdateEvents(ctx, c, taskID, t, u, newScope)

	if err := updateTask(ctx, s.pool, c.TenantID, taskID, u.dbUpdates(newScope)); err != nil {
		return nil, err
	}

	updated, err := getTask(ctx, s.pool, c.TenantID, taskID)
	if err != nil {
		return nil, err
	}
	notifyAgentsOfUpdate(ctx, c, t, updated, toAgent)
	return updated, nil
}

// loadForWrite loads a task the caller is about to change. A task the
// caller can't see reads as missing, not forbidden.
func (s *TaskService) loadForWrite(ctx context.Context, c *services.Caller, taskID uuid.UUID) (*Task, error) {
	t, err := getTask(ctx, s.pool, c.TenantID, taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, services.ErrNotFound
		}
		return nil, err
	}
	if !s.canRead(ctx, c, t) {
		return nil, services.ErrNotFound
	}
	if !s.canWrite(ctx, c, t) {
		return nil, services.ErrForbidden
	}
	return t, nil
}

// dbUpdates maps an UpdateInput onto the columns it writes.
func (u UpdateInput) dbUpdates(newScope *uuid.UUID) TaskUpdates {
	return TaskUpdates{
		Title:          u.Title,
		Description:    u.Description,
		Status:         u.Status,
		Priority:       u.Priority,
		Category:       u.Category,
		BlockedReason:  u.BlockedReason,
		ScopeID:        newScope,
		AssigneeUserID: u.NewAssigneeUserID,
		ClearAssignee:  u.ClearAssignee,
		DueDate:        u.DueDate,
		ClearDueDate:   u.ClearDueDate,
		SnoozedUntil:   u.SnoozedUntil,
		ClearSnooze:    u.ClearSnooze,
	}
}

// appendUpdateEvents writes the audit-log entries for whichever fields an
// Update actually changed. Split out of Update to keep that method's
// branching under the complexity budget. Event-write failures are dropped
// (best-effort log) — the update itself has already been validated.
func (s *TaskService) appendUpdateEvents(ctx context.Context, c *services.Caller, taskID uuid.UUID, t *Task, u UpdateInput, newScope *uuid.UUID) {
	if u.Status != nil && *u.Status != t.Status {
		content := ""
		if u.BlockedReason != nil {
			content = *u.BlockedReason
		}
		_ = appendEvent(ctx, s.pool, c.TenantID, taskID, &c.UserID, "status_change", content, t.Status, *u.Status)
	}
	if newScope != nil && *newScope != t.ScopeID {
		_ = appendEvent(ctx, s.pool, c.TenantID, taskID, &c.UserID, "assignment", "", t.ScopeID.String(), newScope.String())
	}
	if u.NewAssigneeUserID != nil || u.ClearAssignee {
		oldVal := ""
		newVal := ""
		if t.AssigneeUserID != nil {
			oldVal = t.AssigneeUserID.String()
		}
		if u.NewAssigneeUserID != nil {
			newVal = u.NewAssigneeUserID.String()
		}
		if oldVal != newVal {
			_ = appendEvent(ctx, s.pool, c.TenantID, taskID, &c.UserID, "assignee_change", "", oldVal, newVal)
		}
	}
	if u.Priority != nil && *u.Priority != t.Priority {
		_ = appendEvent(ctx, s.pool, c.TenantID, taskID, &c.UserID, "priority_change", "", t.Priority, *u.Priority)
	}
}

// Complete is a shortcut to mark a task as done.
func (s *TaskService) Complete(ctx context.Context, c *services.Caller, taskID uuid.UUID) (*Task, error) {
	done := "done"
	return s.Update(ctx, c, taskID, UpdateInput{Status: &done})
}

// Cancel is a shortcut to soft-delete a task via the 'cancelled' status. The
// row stays in the DB so an admin can recover it with an UPDATE; it just
// drops off the swipe feed.
//
// reason, when given, is kept on the task's log: why it was cancelled is
// what the next person to find it wants to know.
func (s *TaskService) Cancel(ctx context.Context, c *services.Caller, taskID uuid.UUID, reason string) (*Task, error) {
	cancelled := "cancelled"
	t, err := s.Update(ctx, c, taskID, UpdateInput{Status: &cancelled})
	if err != nil {
		return nil, err
	}
	if reason = strings.TrimSpace(reason); reason != "" {
		_ = appendEvent(ctx, s.pool, c.TenantID, taskID, &c.UserID, "comment", "Cancelled: "+reason, "", "")
	}
	return t, nil
}

// AddComment appends a comment to the activity log.
func (s *TaskService) AddComment(ctx context.Context, c *services.Caller, taskID uuid.UUID, content string) error {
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
	return s.addComment(ctx, c, t, content)
}

func (s *TaskService) addComment(ctx context.Context, c *services.Caller, t *Task, content string) error {
	if err := appendEvent(ctx, s.pool, c.TenantID, t.ID, &c.UserID, "comment", content, "", ""); err != nil {
		return err
	}
	// A comment on someone else's desk wakes them if they are an agent.
	// Never the author's own: an agent's summary must not wake itself.
	if t.AssigneeUserID != nil && *t.AssigneeUserID != c.UserID {
		notifyAgentWork(ctx, AgentWorkComment, c, t)
	}
	return nil
}

// A personal task (a user scope) is read by that person, its assignee and
// admins, and by no one in a role.
//
// canRead and canWrite collapse to the same check now that visibility is
// purely role-membership. Admin always wins; otherwise the caller must be
// in the role that owns this task.
func (s *TaskService) canRead(ctx context.Context, c *services.Caller, t *Task) bool {
	if c.IsAdmin {
		return true
	}
	scope, err := getScopeRow(ctx, s.pool, c.TenantID, t.ScopeID)
	if err != nil {
		return false
	}
	// A personal task is also open to its assignee, the agent the person's
	// opt-in sent it to.
	if scope.UserID != nil && t.AssigneeUserID != nil && *t.AssigneeUserID == c.UserID {
		return true
	}
	return c.CanSee([]services.ScopeRef{scope})
}

func (s *TaskService) canWrite(ctx context.Context, c *services.Caller, t *Task) bool {
	return s.canRead(ctx, c, t)
}
