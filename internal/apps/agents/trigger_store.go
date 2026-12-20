package agents

// Rows and queries for trigger_bindings and trigger_optins. Every query
// filters on tenant_id.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
)

// Binding statuses, as the poll leaves them.
const (
	bindingOK      = "ok"
	bindingRefused = "refused"
	bindingError   = "error"
)

// TriggerBinding is one connection of a trigger kind to an agent.
type TriggerBinding struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	Kind        string
	AgentUserID uuid.UUID
	RoleID      uuid.UUID
	Settings    json.RawMessage
	Enabled     bool
	Status      string
	LastError   string
	LastPolled  *time.Time
	CreatedBy   *uuid.UUID
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (b *TriggerBinding) hook() agenthooks.Binding {
	return agenthooks.Binding{
		ID: b.ID, TenantID: b.TenantID, Kind: b.Kind, AgentUserID: b.AgentUserID,
		RoleID: b.RoleID, Settings: b.Settings,
	}
}

const bindingColumns = `tenant_id, id, kind, agent_user_id, role_id, settings, enabled, status,
	last_error, last_polled_at, created_by, created_at, updated_at`

func scanBinding(row pgx.Row) (*TriggerBinding, error) {
	b := &TriggerBinding{}
	err := row.Scan(&b.TenantID, &b.ID, &b.Kind, &b.AgentUserID, &b.RoleID, &b.Settings, &b.Enabled,
		&b.Status, &b.LastError, &b.LastPolled, &b.CreatedBy, &b.CreatedAt, &b.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // not found is not an error
	}
	if err != nil {
		return nil, fmt.Errorf("scanning trigger binding: %w", err)
	}
	return b, nil
}

func getBinding(ctx context.Context, q querier, tenantID, id uuid.UUID) (*TriggerBinding, error) {
	return scanBinding(q.QueryRow(ctx,
		`SELECT `+bindingColumns+` FROM trigger_bindings WHERE tenant_id = $1 AND id = $2`, tenantID, id))
}

// listBindings returns a tenant's bindings, optionally only one kind's or
// one agent's, and optionally only the enabled ones.
func listBindings(ctx context.Context, q querier, tenantID uuid.UUID, kind string, agentID *uuid.UUID, enabledOnly bool) ([]TriggerBinding, error) {
	rows, err := q.Query(ctx, `
		SELECT `+bindingColumns+` FROM trigger_bindings
		WHERE tenant_id = $1 AND ($2 = '' OR kind = $2)
		  AND ($3::uuid IS NULL OR agent_user_id = $3) AND (NOT $4 OR enabled)
		ORDER BY created_at, id`, tenantID, kind, agentID, enabledOnly)
	if err != nil {
		return nil, fmt.Errorf("listing trigger bindings: %w", err)
	}
	defer rows.Close()
	var out []TriggerBinding
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func insertBinding(ctx context.Context, q querier, b *TriggerBinding) error {
	_, err := q.Exec(ctx, `
		INSERT INTO trigger_bindings (tenant_id, id, kind, agent_user_id, role_id, settings, enabled, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		b.TenantID, b.ID, b.Kind, b.AgentUserID, b.RoleID, b.Settings, b.Enabled, b.CreatedBy)
	if err != nil {
		return fmt.Errorf("inserting trigger binding: %w", err)
	}
	return nil
}

// updateBinding writes the fields a person can change. A change resets
// the status: whatever the last poll said is about the old binding.
func updateBinding(ctx context.Context, q querier, b *TriggerBinding, editor uuid.UUID) error {
	_, err := q.Exec(ctx, `
		UPDATE trigger_bindings SET agent_user_id = $3, role_id = $4, settings = $5, enabled = $6,
			status = 'ok', last_error = '', updated_at = now(), last_edited_by = $7
		WHERE tenant_id = $1 AND id = $2`,
		b.TenantID, b.ID, b.AgentUserID, b.RoleID, b.Settings, b.Enabled, editor)
	if err != nil {
		return fmt.Errorf("updating trigger binding: %w", err)
	}
	return nil
}

func deleteBinding(ctx context.Context, q querier, tenantID, id uuid.UUID) (bool, error) {
	tag, err := q.Exec(ctx, `DELETE FROM trigger_bindings WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	if err != nil {
		return false, fmt.Errorf("deleting trigger binding: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// markPolled records how a poll of a binding went.
func markPolled(ctx context.Context, q querier, tenantID, id uuid.UUID, status, why string) error {
	_, err := q.Exec(ctx, `
		UPDATE trigger_bindings SET status = $3, last_error = $4, last_polled_at = now()
		WHERE tenant_id = $1 AND id = $2`, tenantID, id, status, why)
	if err != nil {
		return fmt.Errorf("recording trigger poll: %w", err)
	}
	return nil
}

// setOptin records a person's own choice about a binding.
func setOptin(ctx context.Context, q querier, tenantID, bindingID, userID uuid.UUID, on bool) error {
	_, err := q.Exec(ctx, `
		INSERT INTO trigger_optins (tenant_id, binding_id, user_id, enabled)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (binding_id, user_id) DO UPDATE SET enabled = $4, updated_at = now()`,
		tenantID, bindingID, userID, on)
	if err != nil {
		return fmt.Errorf("recording opt-in: %w", err)
	}
	return nil
}

// clearOptins removes everyone's opt-in to a binding.
func clearOptins(ctx context.Context, q querier, tenantID, bindingID uuid.UUID) error {
	if _, err := q.Exec(ctx, `DELETE FROM trigger_optins WHERE tenant_id = $1 AND binding_id = $2`, tenantID, bindingID); err != nil {
		return fmt.Errorf("clearing opt-ins: %w", err)
	}
	return nil
}

// optedIn lists the people who have switched a binding on.
func optedIn(ctx context.Context, q querier, tenantID, bindingID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := q.Query(ctx, `
		SELECT user_id FROM trigger_optins
		WHERE tenant_id = $1 AND binding_id = $2 AND enabled ORDER BY created_at, user_id`, tenantID, bindingID)
	if err != nil {
		return nil, fmt.Errorf("listing opt-ins: %w", err)
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning opt-in: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// hasOptedIn reports whether a person has switched a binding on.
func hasOptedIn(ctx context.Context, q querier, tenantID, bindingID, userID uuid.UUID) bool {
	var on bool
	err := q.QueryRow(ctx, `
		SELECT enabled FROM trigger_optins WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3`,
		tenantID, bindingID, userID).Scan(&on)
	return err == nil && on
}
