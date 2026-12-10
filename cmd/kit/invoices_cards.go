package main

import (
	"context"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/invoices"
)

// invoicesCardAdapter lets the invoices app post and close cards without
// importing internal/apps/cards, like the vault and menu adapters. The
// cards point at things the invoicing core reported (an approval waiting on
// its own page, a failed payment), so they go through the system paths:
// there is no caller whose scopes to check.
type invoicesCardAdapter struct {
	svc *cards.CardService
}

// approvalDismissOption is the approval card's only option. It runs no
// tool: Kit never decides an approval; the approver does on the core's page.
const approvalDismissOption = "dismiss"

func (a *invoicesCardAdapter) CreateApprovalCard(ctx context.Context, tenantID uuid.UUID, in invoices.CardInput) (uuid.UUID, error) {
	if a.svc == nil {
		return uuid.Nil, nil
	}
	card, err := a.svc.CreateSystemDecision(ctx, tenantID, cards.CardCreateInput{
		Kind:       cards.CardKindDecision,
		Title:      in.Title,
		Body:       in.Body,
		RoleScopes: in.Roles,
		UserScopes: in.UserIDs,
		ExpiresAt:  in.ExpiresAt,
		Decision: &cards.DecisionCreateInput{
			Priority: cards.DecisionPriorityHigh,
			Options: []cards.DecisionOption{{
				OptionID: approvalDismissOption,
				Label:    "Dismiss (decide on the approval page)",
			}},
		},
	})
	if err != nil {
		return uuid.Nil, err
	}
	return card.ID, nil
}

func (a *invoicesCardAdapter) CreateBriefing(ctx context.Context, tenantID uuid.UUID, in invoices.CardInput) (uuid.UUID, error) {
	if a.svc == nil {
		return uuid.Nil, nil
	}
	sev := cards.BriefingSeverity(in.Severity)
	if !sev.Valid() {
		sev = cards.BriefingSeverityInfo
	}
	card, err := a.svc.CreateSystemBriefing(ctx, tenantID, cards.CardCreateInput{
		Kind:       cards.CardKindBriefing,
		Title:      in.Title,
		Body:       in.Body,
		RoleScopes: in.Roles,
		UserScopes: in.UserIDs,
		ExpiresAt:  in.ExpiresAt,
		Briefing:   &cards.BriefingCreateInput{Severity: sev},
	})
	if err != nil {
		return uuid.Nil, err
	}
	return card.ID, nil
}

func (a *invoicesCardAdapter) CloseCard(ctx context.Context, tenantID, cardID uuid.UUID, note string) error {
	if a.svc == nil {
		return nil
	}
	return a.svc.CloseSystemCard(ctx, tenantID, cardID, note)
}
