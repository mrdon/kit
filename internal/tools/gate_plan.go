package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// GateHooks are the two ways a tool takes part in its own gating beyond
// a fixed policy. Both are optional.
type GateHooks struct {
	// GateWhen gates a call of a tool that is not PolicyGate as a whole,
	// when the call is one that needs a person's say (create_job naming
	// a script). It is asked before the approval check, so an approved
	// card's replay still reaches the handler.
	GateWhen func(ec *ExecContext, args json.RawMessage) bool

	// GatePrepare builds the tool's approval card instead of
	// GateCardPreview, for a tool whose card must be written from stored
	// state and tied to it (approve_script). An error means no card is
	// made; its text is the tool's answer. A plan with no title and no
	// body falls back to GateCardPreview and the default framing.
	GatePrepare func(ec *ExecContext, args json.RawMessage) (GatePlan, error)

	// OwnCard marks a tool that is gated by GateWhen, not PolicyGate, and
	// still may only run from the card it prepares (see OwnCardTools).
	OwnCard bool
}

// GateScopes say who sees a gate card, in place of the run's
// GateRoleScopes: the members of some roles, or named people.
type GateScopes struct {
	RoleScopes []string
	UserScopes []uuid.UUID
}

// GatePlan is a card a tool prepared for itself; see GateHooks.
type GatePlan struct {
	Preview GateCardPreview
	// Args, when set, are stored on the card in place of the call's own
	// input, so nothing but what the tool chose is replayed on approval.
	Args json.RawMessage
	// Bind is called with the new card's id, so the tool can record
	// which card may approve what. A failure fails the call.
	Bind func(ctx context.Context, cardID uuid.UUID) error
	// Withdraw is called when Bind failed, to cancel the card just made.
	Withdraw func(ctx context.Context, cardID uuid.UUID)
}

// GateRefused is a GatePrepare that declined to make a card. The call
// did nothing and did not halt; Reason is what the tool says.
type GateRefused struct{ Reason string }

func (g *GateRefused) Error() string { return g.Reason }

// gatesCall reports whether the tool gates this call by its own rule:
// always (PolicyGate), or for this input (GateWhen).
func (d Def) gatesCall(ec *ExecContext, input json.RawMessage) bool {
	return d.DefaultPolicy == PolicyGate || (d.GateWhen != nil && d.GateWhen(ec, input))
}

// gateResult files the card for an intercepted call. A tool that
// declined to make one answers with its reason and does not halt.
func (r *Registry) gateResult(ec *ExecContext, def Def, input json.RawMessage) (ExecResult, error) {
	out, err := r.createGateCard(ec, def, input)
	var refused *GateRefused
	if errors.As(err, &refused) {
		return ExecResult{Output: refused.Reason}, nil
	}
	if err != nil {
		return ExecResult{}, err
	}
	return ExecResult{Output: out, Halted: true}, nil
}

// gatePlan works out the card for a gated call: the tool's own plan when
// it prepares one, else its preview, over the default framing. It
// returns the arguments the card should store.
func gatePlan(ec *ExecContext, def Def, input json.RawMessage) (GateCardPreview, json.RawMessage, GatePlan, error) {
	preview := defaultGateCardPreview(def.Name)
	var plan GatePlan
	if def.GatePrepare != nil {
		var err error
		if plan, err = def.GatePrepare(ec, input); err != nil {
			return preview, nil, plan, &GateRefused{Reason: err.Error()}
		}
	}
	custom := plan.Preview
	if custom.Title == "" && custom.Body == "" && def.GateCardPreview != nil {
		custom = def.GateCardPreview(ec, input)
	}
	if custom.Title != "" {
		preview.Title = custom.Title
	}
	if custom.Body != "" {
		preview.Body = custom.Body
	}
	if custom.ApproveLabel != "" {
		preview.ApproveLabel = custom.ApproveLabel
	}
	if custom.SkipLabel != "" {
		preview.SkipLabel = custom.SkipLabel
	}
	preview.GateScopes = plan.Preview.GateScopes
	preview.Private = plan.Preview.Private || custom.Private
	// A tool with no prepared plan may still name its card's roles
	// through GateCardPreview (an action only admins may approve).
	if len(preview.RoleScopes) == 0 && len(preview.UserScopes) == 0 {
		preview.RoleScopes = custom.RoleScopes
	}
	if len(plan.Args) > 0 {
		input = plan.Args
	}
	return preview, input, plan, nil
}

// bind ties a card just made to what it may approve. When that fails the
// card is withdrawn: one that could never do anything is not left in
// front of a person.
func (p GatePlan) bind(ctx context.Context, tool string, cardID uuid.UUID) error {
	if p.Bind == nil {
		return nil
	}
	err := p.Bind(ctx, cardID)
	if err == nil {
		return nil
	}
	if p.Withdraw != nil {
		p.Withdraw(context.WithoutCancel(ctx), cardID)
	}
	return fmt.Errorf("recording approval card for %q: %w", tool, err)
}
