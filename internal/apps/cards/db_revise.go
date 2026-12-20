package cards

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// reviseDecisionOptionTx updates tool_arguments and/or prompt on a single
// option of a pending card. Preserves tool_name, label, sort_order,
// option_id. Takes FOR UPDATE on the parent card and refuses if not
// pending. The caller is responsible for committing. Returns the refreshed
// option, or ErrAlreadyTerminal / ErrOptionNotFound.
//
// Only tool_arguments and prompt can change; tool_name is write-once at
// creation. This is the narrow-revise path that the chat-revision LLM
// calls; the broader Update path is forbidden on pending cards.
func reviseDecisionOptionTx(
	ctx context.Context, tx pgx.Tx,
	tenantID, cardID uuid.UUID, optionID string,
	newToolArguments *json.RawMessage, newPrompt *string,
) (*DecisionOption, error) {
	var state CardState
	if err := tx.QueryRow(ctx,
		`SELECT state FROM app_cards WHERE tenant_id = $1 AND id = $2 FOR UPDATE`,
		tenantID, cardID,
	).Scan(&state); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrCardNotFound
		}
		return nil, fmt.Errorf("locking card: %w", err)
	}
	if state != CardStatePending {
		return nil, ErrAlreadyTerminal
	}

	// Ensure the option exists before we do anything else. Surfaces a
	// clean ErrOptionNotFound instead of a zero-rows-affected UPDATE.
	existing, err := getDecisionOption(ctx, tx, tenantID, cardID, optionID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, ErrOptionNotFound
	}

	var sets []string
	var args []any
	argN := 3 // $1=tenant_id, $2=card_id, $3=option_id in WHERE
	if newToolArguments != nil {
		argN++
		sets = append(sets, fmt.Sprintf("tool_arguments = $%d", argN))
		args = append(args, nilIfEmptyBytes(*newToolArguments))
	}
	if newPrompt != nil {
		argN++
		sets = append(sets, fmt.Sprintf("prompt = $%d", argN))
		args = append(args, nilIfEmpty(*newPrompt))
	}
	if len(sets) > 0 {
		query := fmt.Sprintf(
			`UPDATE app_card_decision_options SET %s WHERE tenant_id = $1 AND card_id = $2 AND option_id = $3`,
			strings.Join(sets, ", "),
		)
		args = append([]any{tenantID, cardID, optionID}, args...)
		if _, err := tx.Exec(ctx, query, args...); err != nil {
			return nil, fmt.Errorf("updating option: %w", err)
		}
		// The only record that a person changed a card before answering it.
		if _, err := tx.Exec(ctx,
			`UPDATE app_card_decisions SET revised_at = now() WHERE tenant_id = $1 AND card_id = $2`,
			tenantID, cardID,
		); err != nil {
			return nil, fmt.Errorf("stamping card revision: %w", err)
		}
	}

	// Bump parent updated_at so stack re-renders pick up the change.
	if _, err := tx.Exec(ctx,
		`UPDATE app_cards SET updated_at = now() WHERE tenant_id = $1 AND id = $2`,
		tenantID, cardID,
	); err != nil {
		return nil, fmt.Errorf("bumping card updated_at: %w", err)
	}

	return getDecisionOption(ctx, tx, tenantID, cardID, optionID)
}
