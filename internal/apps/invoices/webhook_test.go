package invoices

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func eventBody(t *testing.T, typ string, data map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"id": uuid.NewString(), "type": typ,
		"created": time.Now().UTC().Format(time.RFC3339), "tenant_id": "core-tenant", "data": data})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func deliver(e *testEnv, slug string, body []byte, sig string) int {
	r := httptest.NewRequest(http.MethodPost, "/"+slug+"/apps/invoices/webhook", bytes.NewReader(body))
	r.SetPathValue("slug", slug)
	if sig != "" {
		r.Header.Set(headerSignature, sig)
	}
	var env envelope
	if json.Unmarshal(body, &env) == nil {
		r.Header.Set(headerEventID, env.ID)
	}
	w := httptest.NewRecorder()
	e.app.handleWebhook(w, r)
	return w.Code
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"id":"e1"}`)
	now := time.Now()
	good := sign(body, "inv_whsec_x", now)
	cases := map[string]struct {
		header, secret string
		body           []byte
		want           error
	}{
		"valid":            {good, "inv_whsec_x", body, nil},
		"rotation":         {good + ",v1=deadbeef", "inv_whsec_x", body, nil},
		"wrong secret":     {good, "inv_whsec_y", body, errSigMismatch},
		"tampered body":    {good, "inv_whsec_x", []byte(`{"id":"e2"}`), errSigMismatch},
		"stale":            {sign(body, "inv_whsec_x", now.Add(-10*time.Minute)), "inv_whsec_x", body, errSigExpired},
		"from the future":  {sign(body, "inv_whsec_x", now.Add(10*time.Minute)), "inv_whsec_x", body, errSigExpired},
		"missing":          {"", "inv_whsec_x", body, errSigMissing},
		"no secret stored": {good, "", body, errSigMismatch},
	}
	for name, c := range cases {
		if got := verifySignature(c.header, c.body, c.secret, now); got != c.want { //nolint:errorlint // sentinel identity
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
}

func TestWebhookAcceptRejectReplay(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	owner := newUser(t, e, tenant.ID, "U_OWNER", "Test Owner")
	connect(t, e, tenant.ID, owner.ID, e.core.srv.URL, "inv_key_a", "inv_whsec_a", "U_OWNER")
	e.core.on("list_principals", http.StatusOK, principalsBody("U_OWNER"))

	body := eventBody(t, "approval.requested", map[string]any{"approval_id": "apv_5", "op": "issue_invoice",
		"reason": "discount over the limit", "approval_url": "https://core.example/approvals/apv_5", "approver_role": "owner"})
	now := time.Now()
	if code := deliver(e, tenant.Slug, body, sign(body, "inv_whsec_wrong", now)); code != http.StatusUnauthorized {
		t.Fatalf("wrong secret: %d", code)
	}
	if code := deliver(e, tenant.Slug, body, sign(body, "inv_whsec_a", now.Add(-time.Hour))); code != http.StatusUnauthorized {
		t.Fatalf("stale timestamp: %d", code)
	}
	if code := deliver(e, tenant.Slug, body, ""); code != http.StatusUnauthorized {
		t.Fatalf("unsigned: %d", code)
	}
	if len(e.cards.created) != 0 {
		t.Fatal("a rejected delivery posted a card")
	}
	if code := deliver(e, tenant.Slug, body, sign(body, "inv_whsec_a", now)); code != http.StatusOK {
		t.Fatalf("valid: %d", code)
	}
	if code := deliver(e, tenant.Slug, body, sign(body, "inv_whsec_a", now)); code != http.StatusOK {
		t.Fatalf("replay: %d", code)
	}
	if len(e.cards.created) != 1 || e.cards.created[0].UserIDs[0] != owner.ID {
		t.Fatalf("cards = %+v (a replay must not post twice)", e.cards.created)
	}
	lookup := e.core.callsTo("list_principals")
	if len(lookup) != 1 || lookup[0].Header.Get("Invoices-Agent-Kind") != KindHeadless ||
		lookup[0].Header.Get("Invoices-Acting-User") != "U_OWNER" {
		t.Fatalf("approver lookup calls = %+v", lookup)
	}
}

func TestWebhookDecisionClosesCardAndTellsThread(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	seller := newUser(t, e, tenant.ID, "U_SELLER", "Test Seller")
	owner := newUser(t, e, tenant.ID, "U_OWNER", "Test Owner")
	connect(t, e, tenant.ID, owner.ID, e.core.srv.URL, "inv_key_a", "inv_whsec_a", "U_OWNER")
	e.core.on("issue_invoice", http.StatusAccepted, pendingBody)
	e.core.on("list_principals", http.StatusOK, principalsBody("U_OWNER"))
	inv := invocation{TenantID: tenant.ID, UserID: seller.ID, Scope: SessionScope(uuid.New()),
		Identity: Identity{SlackUserID: "U_SELLER", AgentLabel: AgentSlackChat, AgentKind: KindInteractive},
		Channel:  "C_SALES", ThreadTS: "1700000000.000200"}
	e.app.runTool(t.Context(), inv, "invoices_issue", json.RawMessage(`{"invoice_id":"inv_9"}`))
	if len(e.cards.ids) != 1 {
		t.Fatalf("cards = %d", len(e.cards.ids))
	}

	// The core's own approval.requested for the same approval adds nothing.
	req := eventBody(t, "approval.requested", map[string]any{"approval_id": "apv_77", "op": "issue_invoice",
		"approval_url": "https://core.example/approvals/apv_77", "approver_role": "owner"})
	if code := deliver(e, tenant.Slug, req, sign(req, "inv_whsec_a", time.Now())); code != http.StatusOK || len(e.cards.ids) != 1 {
		t.Fatalf("duplicate approval card: code %d, cards %d", code, len(e.cards.ids))
	}

	decided := eventBody(t, "approval.decided", map[string]any{"approval_id": "apv_77", "status": "approved", "op": "issue_invoice"})
	if code := deliver(e, tenant.Slug, decided, sign(decided, "inv_whsec_a", time.Now())); code != http.StatusOK {
		t.Fatalf("decided: %d", code)
	}
	if note, closed := e.cards.closed[e.cards.ids[0]]; !closed || !strings.Contains(note, "approved") {
		t.Fatalf("card not closed: %v", e.cards.closed)
	}
	issued := eventBody(t, "invoice.issued", map[string]any{"invoice_id": "inv_9", "number": "26014", "total_cents": 123456})
	if code := deliver(e, tenant.Slug, issued, sign(issued, "inv_whsec_a", time.Now())); code != http.StatusOK {
		t.Fatalf("issued: %d", code)
	}
	if len(e.notifier.posts) != 2 || !strings.HasPrefix(e.notifier.posts[0], "C_SALES/1700000000.000200: ") ||
		!strings.Contains(e.notifier.posts[1], "26014") || !strings.Contains(e.notifier.posts[1], "$1234.56") {
		t.Fatalf("thread posts = %v", e.notifier.posts)
	}
}

func TestWebhookUnknownEventAndOtherTenantsSecret(t *testing.T) {
	e := newTestEnv(t)
	a, b := newTenant(t, e), newTenant(t, e)
	ua, ub := newUser(t, e, a.ID, "U_A", "Admin A"), newUser(t, e, b.ID, "U_B", "Admin B")
	connect(t, e, a.ID, ua.ID, e.core.srv.URL, "inv_key_a", "inv_whsec_a", "")
	connect(t, e, b.ID, ub.ID, e.core.srv.URL, "inv_key_b", "inv_whsec_b", "")

	unknown := eventBody(t, "invoice.something_new", map[string]any{"invoice_id": "inv_1"})
	if code := deliver(e, a.Slug, unknown, sign(unknown, "inv_whsec_a", time.Now())); code != http.StatusOK {
		t.Fatalf("unknown event: %d", code)
	}
	// Tenant A's secret must not open tenant B's receiver.
	if code := deliver(e, b.Slug, unknown, sign(unknown, "inv_whsec_a", time.Now())); code != http.StatusUnauthorized {
		t.Fatalf("cross-tenant signature: %d", code)
	}
	if code := deliver(e, "no-such-tenant-"+uuid.NewString()[:6], unknown, sign(unknown, "inv_whsec_a", time.Now())); code != http.StatusNotFound {
		t.Fatalf("unknown slug: %d", code)
	}
}

func TestAwaitingCustomerCardClosesOnUpload(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	u := newUser(t, e, tenant.ID, "U_A", "Admin A")
	connect(t, e, tenant.ID, u.ID, e.core.srv.URL, "inv_key_a", "inv_whsec_a", "")
	waiting := eventBody(t, "invoice.awaiting_customer", map[string]any{"invoice_id": "inv_3", "document_type": "tax_exempt_certificate"})
	uploaded := eventBody(t, "customer.document_uploaded", map[string]any{"invoice_id": "inv_3", "type": "tax_exempt_certificate"})
	for _, body := range [][]byte{waiting, uploaded} {
		if code := deliver(e, tenant.Slug, body, sign(body, "inv_whsec_a", time.Now())); code != http.StatusOK {
			t.Fatalf("delivery: %d", code)
		}
	}
	if len(e.cards.ids) != 1 {
		t.Fatalf("cards = %d", len(e.cards.ids))
	}
	if _, closed := e.cards.closed[e.cards.ids[0]]; !closed {
		t.Fatal("awaiting-customer card stayed open after the upload")
	}
}
