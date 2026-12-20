package task

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// intakeTrigger is one email.new_mail binding as the Tasks settings page
// shows it: an agent that offers to triage this person's mail, and whether
// they have said yes. It is the same switch as set_trigger_optin.
type intakeTrigger struct {
	BindingID uuid.UUID `json:"binding_id"`
	AgentName string    `json:"agent_name"`
	OptedIn   bool      `json:"opted_in"`
}

var errNoSuchTrigger = errors.New("no such email trigger")

// intakeTriggers lists the enabled email.new_mail bindings, oldest first.
func (a *TaskApp) intakeTriggers(ctx context.Context, tenantID, userID uuid.UUID) ([]intakeTrigger, error) {
	rows, err := a.svc.pool.Query(ctx, `
		SELECT b.id, COALESCE(NULLIF(u.display_name, ''), u.slack_user_id, ''), COALESCE(o.enabled, false)
		FROM trigger_bindings b
		JOIN users u ON u.tenant_id = b.tenant_id AND u.id = b.agent_user_id
		LEFT JOIN trigger_optins o ON o.tenant_id = b.tenant_id AND o.binding_id = b.id AND o.user_id = $3
		WHERE b.tenant_id = $1 AND b.kind = $2 AND b.enabled
		ORDER BY b.created_at, b.id`, tenantID, TriggerEmailNewMail, userID)
	if err != nil {
		return nil, fmt.Errorf("listing email triggers: %w", err)
	}
	defer rows.Close()
	out := []intakeTrigger{}
	for rows.Next() {
		var t intakeTrigger
		if err := rows.Scan(&t.BindingID, &t.AgentName, &t.OptedIn); err != nil {
			return nil, fmt.Errorf("reading an email trigger: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// setIntakeTriggers records the person's opt-ins, each for a binding of
// the email.new_mail kind in their own workspace.
func (a *TaskApp) setIntakeTriggers(ctx context.Context, tenantID, userID uuid.UUID, optins map[string]bool) error {
	for id, on := range optins {
		bid, err := uuid.Parse(id)
		if err != nil {
			return errNoSuchTrigger
		}
		tag, err := a.svc.pool.Exec(ctx, `
			INSERT INTO trigger_optins (tenant_id, binding_id, user_id, enabled)
			SELECT b.tenant_id, b.id, $3, $4 FROM trigger_bindings b
			WHERE b.tenant_id = $1 AND b.id = $2 AND b.kind = $5
			ON CONFLICT (binding_id, user_id) DO UPDATE SET enabled = $4, updated_at = now()`,
			tenantID, bid, userID, on, TriggerEmailNewMail)
		if err != nil {
			return fmt.Errorf("recording an email opt-in: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return errNoSuchTrigger
		}
	}
	return nil
}
