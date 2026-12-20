// Package gatecheck is what a tool that prepares its own approval card asks
// when its approved call arrives: was this really that card? A token alone
// says only that some card was answered.
package gatecheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotCovered is returned when the card does not hold this call.
var ErrNotCovered = errors.New("this approval card is out of date or does not match this action; ask again to get a fresh card")

// Verify refuses a call the card did not show: the card must have been built
// by the tool registry's gate path (built_by_gate, never settable by a tool
// argument, so not a card anyone wrote with create_decision) and must hold an
// option for this tool whose arguments are exactly input.
func Verify(ctx context.Context, pool *pgxpool.Pool, tenantID, cardID uuid.UUID, tool string, input json.RawMessage) error {
	rows, err := pool.Query(ctx, `
		SELECT o.tool_arguments
		FROM app_card_decisions d
		JOIN app_card_decision_options o ON o.card_id = d.card_id AND o.tenant_id = d.tenant_id
		WHERE d.tenant_id = $1 AND d.card_id = $2 AND d.is_gate_artifact AND d.built_by_gate AND o.tool_name = $3`,
		tenantID, cardID, tool)
	if err != nil {
		return fmt.Errorf("reading the approval card: %w", err)
	}
	defer rows.Close()
	var want any
	if err := json.Unmarshal(input, &want); err != nil {
		return fmt.Errorf("parsing input: %w", err)
	}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return fmt.Errorf("reading the approval card: %w", err)
		}
		var got any
		if json.Unmarshal(raw, &got) == nil && reflect.DeepEqual(got, want) {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading the approval card: %w", err)
	}
	return fmt.Errorf("%s: %w", tool, ErrNotCovered)
}

// Built is the lighter check for a tool whose arguments the approval does
// not carry in a form worth comparing: the card must have been built by the
// registry's gate path and hold an option for this tool.
func Built(ctx context.Context, pool *pgxpool.Pool, tenantID, cardID uuid.UUID, tool string) error {
	var ok bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM app_card_decisions d
			JOIN app_card_decision_options o ON o.card_id = d.card_id AND o.tenant_id = d.tenant_id
			WHERE d.tenant_id = $1 AND d.card_id = $2 AND d.is_gate_artifact AND d.built_by_gate AND o.tool_name = $3)`,
		tenantID, cardID, tool).Scan(&ok)
	if err != nil {
		return fmt.Errorf("reading the approval card: %w", err)
	}
	if !ok {
		return fmt.Errorf("%s: %w", tool, ErrNotCovered)
	}
	return nil
}
