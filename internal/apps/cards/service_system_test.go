package cards

import (
	"context"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/testdb"
)

func TestCloseSystemCard(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	tenantID := newExpiryTenant(t, pool)
	other := newExpiryTenant(t, pool)
	svc := NewService(pool)

	decision, err := svc.CreateSystemDecision(ctx, tenantID, CardCreateInput{
		Kind: CardKindDecision, Title: "Approval needed", Body: "Open the approval page.",
		Decision: &DecisionCreateInput{Priority: DecisionPriorityHigh,
			Options: []DecisionOption{{OptionID: "dismiss", Label: "Dismiss"}}},
	})
	if err != nil {
		t.Fatalf("creating decision: %v", err)
	}
	briefing := insertCardRow(t, pool, tenantID, CardStatePending, nil, nil)

	// Another tenant's id for the same card must not reach it.
	if err := svc.CloseSystemCard(ctx, other, decision.ID, "nope"); err != nil {
		t.Fatalf("cross-tenant close: %v", err)
	}
	if st, _ := cardState(t, pool, decision.ID); st != CardStatePending {
		t.Fatalf("cross-tenant close changed the card: %s", st)
	}

	if err := svc.CloseSystemCard(ctx, tenantID, decision.ID, "Decided elsewhere: approved."); err != nil {
		t.Fatalf("closing decision: %v", err)
	}
	if err := svc.CloseSystemCard(ctx, tenantID, briefing, ""); err != nil {
		t.Fatalf("closing briefing: %v", err)
	}
	if st, _ := cardState(t, pool, decision.ID); st != CardStateCancelled {
		t.Fatalf("decision state = %s", st)
	}
	if st, _ := cardState(t, pool, briefing); st != CardStateArchived {
		t.Fatalf("briefing state = %s", st)
	}
	got, err := getCard(ctx, pool, tenantID, decision.ID)
	if err != nil || !strings.HasSuffix(got.Body, "Decided elsewhere: approved.") || got.Decision.ResolvedOptionID != "" {
		t.Fatalf("closed decision = %+v, %v", got, err)
	}
	// Closing again is a no-op, not a second note.
	if err := svc.CloseSystemCard(ctx, tenantID, decision.ID, "again"); err != nil {
		t.Fatalf("re-close: %v", err)
	}
	if again, _ := getCard(ctx, pool, tenantID, decision.ID); strings.Contains(again.Body, "again") {
		t.Fatal("a terminal card was edited")
	}
}
