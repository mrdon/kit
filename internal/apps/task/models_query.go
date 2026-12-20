package task

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// listTasks returns tasks visible to the caller. Visibility is now purely
// role membership: a non-admin caller sees a task iff they're in the role
// the task is scoped to. Admin (userID == nil) bypasses the scope filter.
func listTasks(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, userID *uuid.UUID, roleIDs []uuid.UUID, f TaskFilters) ([]Task, error) {
	query, args := buildListQuery(tenantID, userID, roleIDs, f)
	return queryTasks(ctx, pool, query, args)
}

func buildListQuery(tenantID uuid.UUID, userID *uuid.UUID, roleIDs []uuid.UUID, f TaskFilters) (string, []any) {
	var b strings.Builder
	args := []any{tenantID}
	argN := 1

	b.WriteString(`SELECT ` + taskColumns + ` FROM app_tasks t`)

	needScopeJoin := userID != nil || f.RoleName != ""
	if needScopeJoin {
		b.WriteString(` JOIN scopes sc ON sc.id = t.scope_id`)
	}
	b.WriteString(` WHERE t.tenant_id = $1`)

	if userID != nil {
		// Role membership = visibility. Without any roles the caller sees
		// nothing scoped (default deny).
		// A personal task (user scope) is also visible to its person and to
		// its assignee, the agent it was sent to; never to a role.
		argN++
		args = append(args, *userID)
		me := argN
		argN++
		args = append(args, roleIDs)
		fmt.Fprintf(&b, ` AND (sc.role_id = ANY($%d) OR sc.user_id = $%d OR (sc.user_id IS NOT NULL AND t.assignee_user_id = $%d))`,
			argN, me, me)
	}

	if f.Status != "" {
		argN++
		fmt.Fprintf(&b, ` AND t.status = $%d`, argN)
		args = append(args, f.Status)
	} else if !f.IncludeClosed && f.ClosedSince == nil {
		b.WriteString(` AND t.status NOT IN ('done','cancelled')`)
	}

	if f.Priority != "" {
		argN++
		fmt.Fprintf(&b, ` AND t.priority = $%d`, argN)
		args = append(args, f.Priority)
	}

	if f.Category != "" {
		argN++
		fmt.Fprintf(&b, ` AND t.category = $%d`, argN)
		args = append(args, f.Category)
	}

	if f.AssignedToMe && userID != nil {
		argN++
		fmt.Fprintf(&b, ` AND t.assignee_user_id = $%d`, argN)
		args = append(args, *userID)
	} else if f.AssigneeUserID != nil {
		argN++
		fmt.Fprintf(&b, ` AND t.assignee_user_id = $%d`, argN)
		args = append(args, *f.AssigneeUserID)
	}
	if f.Unassigned {
		b.WriteString(` AND t.assignee_user_id IS NULL`)
	}

	if f.RoleName != "" {
		argN++
		fmt.Fprintf(&b, ` AND sc.role_id = (SELECT id FROM roles WHERE tenant_id = $1 AND name = $%d)`, argN)
		args = append(args, f.RoleName)
	}

	if f.Search != "" {
		argN++
		fmt.Fprintf(&b, ` AND to_tsvector('english', coalesce(t.title, '') || ' ' || coalesce(t.description, '')) @@ plainto_tsquery('english', $%d)`, argN)
		args = append(args, f.Search)
	}

	if f.Overdue {
		b.WriteString(` AND t.due_date < CURRENT_DATE AND t.status NOT IN ('done','cancelled')`)
	}

	if f.ClosedSince != nil {
		argN++
		fmt.Fprintf(&b, ` AND t.closed_at >= $%d`, argN)
		args = append(args, *f.ClosedSince)
	}

	b.WriteString(` ORDER BY CASE t.priority WHEN 'blocker' THEN 0 WHEN 'high' THEN 1 WHEN 'normal' THEN 2 END, t.due_date ASC NULLS LAST, t.created_at DESC`)

	limit := f.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	argN++
	fmt.Fprintf(&b, ` LIMIT $%d`, argN)
	args = append(args, limit)

	return b.String(), args
}

func queryTasks(ctx context.Context, pool *pgxpool.Pool, query string, args []any) ([]Task, error) {
	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing tasks: %w", err)
	}
	defer rows.Close()

	var tasks []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning task: %w", err)
		}
		tasks = append(tasks, *t)
	}
	return tasks, rows.Err()
}
