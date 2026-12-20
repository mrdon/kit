package tools

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
)

// GatePlan is a card a tool prepared for itself; see Def.GatePrepare.
type GatePlan struct {
	Preview GateCardPreview
	// Args, when set, are stored on the card in place of the call's own
	// input, so nothing but what the tool chose is replayed on approval.
	Args json.RawMessage
	// Bind is called with the new card's id, so the tool can record
	// which card may approve what. A failure fails the call.
	Bind func(ctx context.Context, cardID uuid.UUID) error
}

// GateRefused is a GatePrepare that declined to make a card. The call
// did nothing and did not halt; Reason is what the tool says.
type GateRefused struct{ Reason string }

func (g *GateRefused) Error() string { return g.Reason }
