package invoices

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestDigestActsAsOwnerHeadless(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	owner := newUser(t, e, tenant.ID, "U_OWNER", "Test Owner")
	connect(t, e, tenant.ID, owner.ID, e.core.srv.URL, "inv_key_a", "inv_whsec_a", "U_OWNER")
	e.core.on("list_attention", http.StatusOK, ok(`{"count":2,"items":[`+
		`{"kind":"invoice_overdue","description":"Invoice 26001 to Example Taproom is 12 days past due."},`+
		`{"kind":"draft_stale","description":"Draft for Sample Bar untouched for 4 days."}]}`))

	posted, err := e.app.RunDigest(context.Background(), tenant.ID)
	if err != nil || !posted {
		t.Fatalf("posted = %v, err = %v", posted, err)
	}
	call := e.core.callsTo("list_attention")[0]
	if call.Header.Get("Invoices-Agent") != AgentScheduler || call.Header.Get("Invoices-Agent-Kind") != KindHeadless ||
		call.Header.Get("Invoices-Acting-User") != "U_OWNER" {
		t.Fatalf("headers = %v", call.Header)
	}
	card := e.cards.created[0]
	if len(card.UserIDs) != 1 || card.UserIDs[0] != owner.ID || !strings.Contains(card.Body, "12 days past due") ||
		card.ExpiresAt == nil {
		t.Fatalf("digest card = %+v", card)
	}
}

func TestDigestSkipsWithoutOwnerOrItems(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	u := newUser(t, e, tenant.ID, "U_A", "Admin A")
	connect(t, e, tenant.ID, u.ID, e.core.srv.URL, "inv_key_a", "", "")
	if posted, err := e.app.RunDigest(context.Background(), tenant.ID); err != nil || posted {
		t.Fatalf("no owner: posted = %v, err = %v", posted, err)
	}
	if len(e.core.calls) != 0 {
		t.Fatal("digest called the core with no one to act for")
	}
}
