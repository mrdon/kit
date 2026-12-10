package cards

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// CloseSystemCard takes a pending card out of the stack on behalf of Kit
// itself, when the thing it pointed at was settled somewhere else (e.g. an
// approval decided on an outside system's own page). A decision becomes
// resolved with no option chosen and nothing executed; a briefing is
// archived. note is appended to the body so the card's history says why.
//
// Like CreateSystem{Decision,Briefing}, it skips caller scope checks and
// must only be reached from trusted internal code paths, never from an
// agent, MCP or web surface. It cannot change options, scopes or tool
// arguments, so it cannot turn a card into something that runs a tool.
// A card that is already terminal, or missing, is left alone.
func (s *CardService) CloseSystemCard(ctx context.Context, tenantID, cardID uuid.UUID, note string) error {
	card, err := getCard(ctx, s.pool, tenantID, cardID)
	if err != nil {
		return fmt.Errorf("loading card: %w", err)
	}
	if card == nil || card.State != CardStatePending {
		return nil
	}
	state := CardStateArchived
	if card.Kind == CardKindDecision {
		state = CardStateResolved
	}
	u := CardUpdates{State: &state}
	if note != "" {
		body := card.Body + "\n\n---\n" + note
		u.Body = &body
	}
	if _, err := updateCardTx(ctx, s.pool, tenantID, cardID, u); err != nil {
		return fmt.Errorf("closing card: %w", err)
	}
	return nil
}
