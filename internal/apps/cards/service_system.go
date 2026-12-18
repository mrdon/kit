package cards

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// CloseSystemCard takes a pending card out of the stack on behalf of Kit
// itself, when the thing it pointed at was settled somewhere else (e.g. an
// approval decided on an outside system's own page). A decision becomes
// cancelled with no option chosen and nothing executed (nobody picked an
// option in Kit); a briefing is archived. note is appended to the body so
// the card's history says why.
//
// Like CreateSystem{Decision,Briefing}, it skips caller scope checks and
// must only be reached from trusted internal code paths, never from an
// agent, MCP or web surface. It cannot change options, scopes or tool
// arguments, so it cannot turn a card into something that runs a tool.
// A card that is already terminal, or missing, is left alone: the update
// only matches a pending card, so it can't overwrite a person's concurrent
// resolve or dismiss.
func (s *CardService) CloseSystemCard(ctx context.Context, tenantID, cardID uuid.UUID, note string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE app_cards
		SET state = CASE WHEN kind = $3 THEN $4 ELSE $5 END,
		    body = CASE WHEN $6 = '' THEN body ELSE body || E'\n\n---\n' || $6 END,
		    terminal_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND state = $7`,
		tenantID, cardID, string(CardKindDecision), string(CardStateCancelled), string(CardStateArchived), note,
		string(CardStatePending))
	if err != nil {
		return fmt.Errorf("closing card: %w", err)
	}
	return nil
}
