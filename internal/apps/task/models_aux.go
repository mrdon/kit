package task

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
)

func appendEvent(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID uuid.UUID, authorID *uuid.UUID, eventType, content, oldValue, newValue string) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO app_task_events (tenant_id, task_id, author_id, event_type, content, old_value, new_value)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		tenantID, taskID, authorID, eventType,
		nilIfEmpty(content), nilIfEmpty(oldValue), nilIfEmpty(newValue),
	)
	if err != nil {
		return fmt.Errorf("appending task event: %w", err)
	}
	return nil
}

func getRecentEvents(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID uuid.UUID, limit int) ([]TaskEvent, error) {
	rows, err := pool.Query(ctx, `
		SELECT id, tenant_id, task_id, author_id, event_type, content, old_value, new_value, created_at
		FROM app_task_events
		WHERE tenant_id = $1 AND task_id = $2
		ORDER BY created_at DESC
		LIMIT $3`,
		tenantID, taskID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("getting task events: %w", err)
	}
	defer rows.Close()

	var events []TaskEvent
	for rows.Next() {
		var e TaskEvent
		var content, oldValue, newValue *string
		if err := rows.Scan(&e.ID, &e.TenantID, &e.TaskID, &e.AuthorID, &e.EventType, &content, &oldValue, &newValue, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning task event: %w", err)
		}
		if content != nil {
			e.Content = *content
		}
		if oldValue != nil {
			e.OldValue = *oldValue
		}
		if newValue != nil {
			e.NewValue = *newValue
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// getScopeRow returns the scope row for a single scope_id, used for
// in-memory access checks via services.Caller.CanSee.
func getScopeRow(ctx context.Context, pool *pgxpool.Pool, tenantID, scopeID uuid.UUID) (models.ScopeRow, error) {
	var r models.ScopeRow
	err := pool.QueryRow(ctx, `
		SELECT id, role_id, user_id FROM scopes WHERE tenant_id = $1 AND id = $2`,
		tenantID, scopeID,
	).Scan(&r.ID, &r.RoleID, &r.UserID)
	if err != nil {
		return models.ScopeRow{}, fmt.Errorf("loading scope %s: %w", scopeID, err)
	}
	return r, nil
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// listCategories returns the distinct non-empty category labels in use across
// a tenant's active tasks, most-used first. Fed to the categorizer so it
// reuses an existing label before coining a new one (keeps the set from
// sprawling) and to the console as the chip's picklist.
func listCategories(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) ([]string, error) {
	rows, err := pool.Query(ctx, `
		SELECT category FROM app_tasks
		WHERE tenant_id = $1 AND category IS NOT NULL AND category <> ''
		  AND status NOT IN ('done','cancelled')
		GROUP BY category
		ORDER BY count(*) DESC, category ASC
		LIMIT 50`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("listing categories: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, fmt.Errorf("scanning category: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// setTaskCategory writes a single task's category. Used by the async
// categorizer; a no-op (zero rows) when the task has since been deleted.
func setTaskCategory(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID uuid.UUID, category string) error {
	if _, err := pool.Exec(ctx,
		`UPDATE app_tasks SET category = $3, updated_at = now() WHERE tenant_id = $1 AND id = $2`,
		tenantID, taskID, nilIfEmpty(category),
	); err != nil {
		return fmt.Errorf("writing category: %w", err)
	}
	return nil
}

// setTaskResolutions writes the full resolutions array for a task, replacing
// whatever was there. Writing an empty slice stores JSON [] (not NULL) so
// callers can distinguish "Haiku ran and nothing fit" from "not yet run".
// A no-op (zero rows affected) when the task has been deleted.
func setTaskResolutions(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID uuid.UUID, resolutions []Resolution) error {
	if resolutions == nil {
		resolutions = []Resolution{}
	}
	payload, err := json.Marshal(resolutions)
	if err != nil {
		return fmt.Errorf("encoding resolutions: %w", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE app_tasks SET resolutions = $3, updated_at = now() WHERE tenant_id = $1 AND id = $2`,
		tenantID, taskID, payload,
	); err != nil {
		return fmt.Errorf("writing resolutions: %w", err)
	}
	return nil
}

// removeTaskResolution drops the resolution with the matching id from the
// stored array. Uses a jsonb subselect so concurrent removes of different
// ids don't race on array indices.
func removeTaskResolution(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID uuid.UUID, resolutionID string) error {
	if _, err := pool.Exec(ctx, `
		UPDATE app_tasks
		SET resolutions = COALESCE(
			(SELECT jsonb_agg(elem)
			 FROM jsonb_array_elements(resolutions) AS elem
			 WHERE elem->>'id' <> $3),
			'[]'::jsonb),
		    updated_at = now()
		WHERE tenant_id = $1 AND id = $2`,
		tenantID, taskID, resolutionID,
	); err != nil {
		return fmt.Errorf("removing resolution: %w", err)
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
