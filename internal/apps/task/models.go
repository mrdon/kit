package task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Task priority levels, highest first. The DB CHECK constraint (migration
// 058) is the source of truth for what's storable; these constants keep
// Go-side defaults and comparisons from drifting into raw string literals.
const (
	PriorityBlocker = "blocker"
	PriorityHigh    = "high"
	PriorityNormal  = "normal"
)

// DefaultPriority is applied when a task is created without one.
const DefaultPriority = PriorityNormal

// Priorities lists the valid priority values, highest first.
var Priorities = []string{PriorityBlocker, PriorityHigh, PriorityNormal}

// ValidPriority reports whether p is one of the storable priority values.
// Callers validate before insert/update so a stale value (e.g. the old
// low/medium/urgent scale) surfaces as a clean 400 instead of a raw DB
// CHECK-constraint violation surfaced as a 500.
func ValidPriority(p string) bool {
	return slices.Contains(Priorities, p)
}

// Task represents a task item.
type Task struct {
	ID             uuid.UUID    `json:"id"`
	TenantID       uuid.UUID    `json:"tenant_id"`
	Title          string       `json:"title"`
	Description    string       `json:"description,omitempty"`
	Status         string       `json:"status"`
	Priority       string       `json:"priority"`
	Category       string       `json:"category,omitempty"`
	BlockedReason  string       `json:"blocked_reason,omitempty"`
	ScopeID        uuid.UUID    `json:"scope_id"`
	AssigneeUserID *uuid.UUID   `json:"assignee_user_id,omitempty"`
	DueDate        *time.Time   `json:"due_date,omitempty"`
	SnoozedUntil   *time.Time   `json:"snoozed_until,omitempty"`
	Resolutions    []Resolution `json:"resolutions,omitempty"`
	CreatedAt      time.Time    `json:"created_at"`
	UpdatedAt      time.Time    `json:"updated_at"`
	ClosedAt       *time.Time   `json:"closed_at,omitempty"`
	// DedupKey, when set, makes creation idempotent via a tenant-wide unique
	// index that spans all statuses. Set by the email-intake path (derived
	// from the source email) so repeated scans never spawn duplicate tasks.
	// Not selected back by list/get queries — it is write-only provenance.
	DedupKey string `json:"dedup_key,omitempty"`

	// OriginSlackChannel and OriginSlackThreadTS are the Slack thread the
	// work was asked in, when there was one: an agent assigned the task
	// replies there. Empty for tasks made anywhere else.
	OriginSlackChannel  string `json:"origin_slack_channel,omitempty"`
	OriginSlackThreadTS string `json:"origin_slack_thread_ts,omitempty"`
	// OriginSlackMessageTS is the message the work was asked in, which
	// is where an agent's status reactions go. It differs from the thread
	// when the request was itself a reply.
	OriginSlackMessageTS string `json:"origin_slack_message_ts,omitempty"`
	// OnBehalfOf is the task's subject user, carried into every agent run
	// on it. Nil for most tasks: asking for work doesn't make you its
	// subject.
	OnBehalfOf *uuid.UUID `json:"on_behalf_of,omitempty"`
	// TriggerBindingID is the trigger binding whose poll opened the task
	// (agenthooks): what lets the end of a run on it reach the kind.
	// Written only by OpenForAgent, never by a tool.
	TriggerBindingID *uuid.UUID `json:"trigger_binding_id,omitempty"`
	// UntrustedInput: opened from a kind that reads input anyone can write.
	UntrustedInput bool `json:"untrusted_input,omitempty"`
	// FromMail: built from an email, so text a stranger wrote reached its
	// fields. A run on it may hold external tools, but each gate card it
	// raises names whose mail it came from (FromMailUserID).
	FromMail       bool       `json:"from_mail,omitempty"`
	FromMailUserID *uuid.UUID `json:"from_mail_user_id,omitempty"`
	// ReplyMessageID, ReplyFrom and ReplySubject name the message a routed
	// task is a reply to, read off the run's batch by code. send_email in a
	// run on the task threads under it. They are other people's words: never
	// shown unquoted, never part of the JSON the task is sent as.
	ReplyMessageID string `json:"-"`
	ReplyFrom      string `json:"-"`
	ReplySubject   string `json:"-"`
}

// TaskEvent represents an entry in the activity log.
type TaskEvent struct {
	ID        uuid.UUID  `json:"id"`
	TenantID  uuid.UUID  `json:"tenant_id"`
	TaskID    uuid.UUID  `json:"task_id"`
	AuthorID  *uuid.UUID `json:"author_id,omitempty"`
	EventType string     `json:"event_type"`
	Content   string     `json:"content,omitempty"`
	OldValue  string     `json:"old_value,omitempty"`
	NewValue  string     `json:"new_value,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

// TaskFilters holds optional filters for listing tasks.
type TaskFilters struct {
	Status         string
	Priority       string
	Category       string     // filter by exact category label
	AssignedToMe   bool       // sugar for AssigneeUserID = caller
	AssigneeUserID *uuid.UUID // filter by exact assignee
	Unassigned     bool       // filter to assignee_user_id IS NULL
	RoleName       string     // human-friendly role name; resolved at query time
	Search         string
	Overdue        bool
	ClosedSince    *time.Time
	// IncludeClosed admits done/cancelled rows when Status is empty. Default
	// (false) excludes them so a generic list_tasks call doesn't drag the
	// full history into agent context. An explicit Status filter or a
	// ClosedSince window already implies the caller wants closed rows, so
	// this flag is only consulted for the unfiltered case.
	IncludeClosed bool
	// Limit caps the number of rows returned. 0 means the default
	// (defaultListLimit); values above maxListLimit are clamped. Raising it is
	// how the email-intake dedup read sees the full task set — including
	// cancelled rows — instead of a truncated first page.
	Limit int
}

const (
	// defaultListLimit bounds a normal list_tasks call so browsing doesn't drag
	// the full history into agent context.
	defaultListLimit = 50
	// maxListLimit is the hard ceiling any caller can request — high enough for
	// a complete dedup view of a real tenant, low enough to stay sane.
	maxListLimit = 500
)

// TaskUpdates holds optional fields for updating a task.
type TaskUpdates struct {
	Title          *string
	Description    *string
	Status         *string
	Priority       *string
	Category       *string
	BlockedReason  *string
	ScopeID        *uuid.UUID
	AssigneeUserID *uuid.UUID
	ClearAssignee  bool
	DueDate        *time.Time
	ClearDueDate   bool
	SnoozedUntil   *time.Time
	ClearSnooze    bool
}

// taskColumns is the SELECT list for app_tasks, always aliased as t. in the
// query — the alias is required because list queries JOIN scopes which has
// its own id/tenant_id columns.
const taskColumns = `t.id, t.tenant_id, t.title, t.description, t.status, t.priority, t.category, t.blocked_reason, t.scope_id, t.assignee_user_id, t.due_date, t.snoozed_until, t.resolutions, t.created_at, t.updated_at, t.closed_at, t.origin_slack_channel, t.origin_slack_thread_ts, t.on_behalf_of, t.origin_slack_message_ts, t.trigger_binding_id, t.untrusted_input, t.from_mail, t.from_mail_user_id, t.reply_message_id, t.reply_from, t.reply_subject`

func scanTask(row interface{ Scan(...any) error }) (*Task, error) {
	var t Task
	var description, category, blockedReason *string
	var dueDate, snoozedUntil *time.Time
	var originChannel, originThread, originMessage, replyID, replyFrom, replySubject *string
	var resolutionsJSON []byte
	err := row.Scan(
		&t.ID, &t.TenantID, &t.Title, &description,
		&t.Status, &t.Priority, &category, &blockedReason,
		&t.ScopeID, &t.AssigneeUserID, &dueDate, &snoozedUntil,
		&resolutionsJSON,
		&t.CreatedAt, &t.UpdatedAt, &t.ClosedAt,
		&originChannel, &originThread, &t.OnBehalfOf, &originMessage, &t.TriggerBindingID, &t.UntrustedInput, &t.FromMail, &t.FromMailUserID,
		&replyID, &replyFrom, &replySubject,
	)
	if err != nil {
		return nil, err
	}
	if originChannel != nil {
		t.OriginSlackChannel = *originChannel
	}
	if originThread != nil {
		t.OriginSlackThreadTS = *originThread
	}
	if originMessage != nil {
		t.OriginSlackMessageTS = *originMessage
	}
	t.ReplyMessageID, t.ReplyFrom, t.ReplySubject = deref(replyID), deref(replyFrom), deref(replySubject)
	if description != nil {
		t.Description = *description
	}
	if category != nil {
		t.Category = *category
	}
	if blockedReason != nil {
		t.BlockedReason = *blockedReason
	}
	t.DueDate = dueDate
	t.SnoozedUntil = snoozedUntil
	if len(resolutionsJSON) > 0 {
		if err := json.Unmarshal(resolutionsJSON, &t.Resolutions); err != nil {
			return nil, fmt.Errorf("decoding resolutions: %w", err)
		}
	}
	return &t, nil
}

// createTask inserts a new task. When t.DedupKey is set the insert is
// idempotent: the app_tasks_dedup_key_unique index (migration 068) spans every
// status, so a source that already produced a task — even one since cancelled —
// collides. On collision DO NOTHING suppresses the insert; we load the existing
// row into t and report existed=true so the caller points at the original
// instead of creating a duplicate. Tasks without a key are never constrained.
func createTask(ctx context.Context, pool *pgxpool.Pool, t *Task) (existed bool, err error) {
	err = pool.QueryRow(ctx, `
		INSERT INTO app_tasks (tenant_id, title, description, status, priority, scope_id, assignee_user_id, due_date, dedup_key,
			origin_slack_channel, origin_slack_thread_ts, on_behalf_of, origin_slack_message_ts, trigger_binding_id, untrusted_input, from_mail, from_mail_user_id,
			reply_message_id, reply_from, reply_subject)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
		ON CONFLICT (tenant_id, dedup_key) WHERE dedup_key IS NOT NULL DO NOTHING
		RETURNING id, created_at, updated_at`,
		t.TenantID, t.Title, nilIfEmpty(t.Description), t.Status, t.Priority,
		t.ScopeID, t.AssigneeUserID, t.DueDate, nilIfEmpty(t.DedupKey),
		nilIfEmpty(t.OriginSlackChannel), nilIfEmpty(t.OriginSlackThreadTS), t.OnBehalfOf,
		nilIfEmpty(t.OriginSlackMessageTS), t.TriggerBindingID, t.UntrustedInput, t.FromMail, t.FromMailUserID,
		nilIfEmpty(t.ReplyMessageID), nilIfEmpty(t.ReplyFrom), nilIfEmpty(t.ReplySubject),
	).Scan(&t.ID, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// DO NOTHING suppressed the insert: a task with this dedup_key already
		// exists. Load it so the caller can reference the original.
		row := pool.QueryRow(ctx,
			`SELECT `+taskColumns+` FROM app_tasks t WHERE t.tenant_id = $1 AND t.dedup_key = $2`,
			t.TenantID, t.DedupKey)
		existing, e := scanTask(row)
		if e != nil {
			return false, fmt.Errorf("loading existing task for dedup key: %w", e)
		}
		*t = *existing
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

func getTask(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID uuid.UUID) (*Task, error) {
	row := pool.QueryRow(ctx,
		`SELECT `+taskColumns+` FROM app_tasks t WHERE t.tenant_id = $1 AND t.id = $2`,
		tenantID, taskID,
	)
	t, err := scanTask(row)
	if err != nil {
		return nil, fmt.Errorf("getting task: %w", err)
	}
	return t, nil
}

func updateTask(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID uuid.UUID, u TaskUpdates) error {
	var sets []string
	var args []any
	argN := 2
	args = append(args, tenantID, taskID)

	if u.Title != nil {
		argN++
		sets = append(sets, fmt.Sprintf("title = $%d", argN))
		args = append(args, *u.Title)
	}
	if u.Description != nil {
		argN++
		sets = append(sets, fmt.Sprintf("description = $%d", argN))
		args = append(args, *u.Description)
	}
	if u.Status != nil {
		argN++
		sets = append(sets, fmt.Sprintf("status = $%d", argN))
		args = append(args, *u.Status)
		if *u.Status == "done" || *u.Status == "cancelled" {
			sets = append(sets, "closed_at = now()")
		} else {
			sets = append(sets, "closed_at = NULL")
		}
	}
	if u.Priority != nil {
		argN++
		sets = append(sets, fmt.Sprintf("priority = $%d", argN))
		args = append(args, *u.Priority)
	}
	if u.Category != nil {
		argN++
		sets = append(sets, fmt.Sprintf("category = $%d", argN))
		args = append(args, nilIfEmpty(*u.Category))
	}
	if u.BlockedReason != nil {
		argN++
		sets = append(sets, fmt.Sprintf("blocked_reason = $%d", argN))
		args = append(args, *u.BlockedReason)
	} else if u.Status != nil && *u.Status != "blocked" {
		sets = append(sets, "blocked_reason = NULL")
	}
	if u.ScopeID != nil {
		argN++
		sets = append(sets, fmt.Sprintf("scope_id = $%d", argN))
		args = append(args, *u.ScopeID)
	}
	if u.AssigneeUserID != nil {
		argN++
		sets = append(sets, fmt.Sprintf("assignee_user_id = $%d", argN))
		args = append(args, *u.AssigneeUserID)
	} else if u.ClearAssignee {
		sets = append(sets, "assignee_user_id = NULL")
	}
	if u.DueDate != nil {
		argN++
		sets = append(sets, fmt.Sprintf("due_date = $%d", argN))
		args = append(args, *u.DueDate)
	}
	if u.ClearDueDate {
		sets = append(sets, "due_date = NULL")
	}
	if u.SnoozedUntil != nil {
		argN++
		sets = append(sets, fmt.Sprintf("snoozed_until = $%d", argN))
		args = append(args, *u.SnoozedUntil)
	}
	if u.ClearSnooze {
		sets = append(sets, "snoozed_until = NULL")
	}

	if len(sets) == 0 {
		return nil
	}

	sets = append(sets, "updated_at = now()")
	query := fmt.Sprintf(`UPDATE app_tasks SET %s WHERE tenant_id = $1 AND id = $2`, strings.Join(sets, ", "))
	_, err := pool.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("updating task: %w", err)
	}
	return nil
}
