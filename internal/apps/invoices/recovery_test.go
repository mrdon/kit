package invoices

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A failed card post must not leave the approval claimed with no card: the
// core's retry has to be able to post it.
func TestFailedApprovalCardIsPostedOnRetry(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	owner := newUser(t, e, tenant.ID, "U_OWNER", "Test Owner")
	connect(t, e, tenant.ID, owner.ID, e.core.srv.URL, "inv_key_a", "inv_whsec_a", "U_OWNER")
	e.core.on("list_principals", http.StatusOK, principalsBody("U_OWNER"))
	e.cards.failCreates = 1

	body := eventBody(t, "approval.requested", map[string]any{"approval_id": "apv_r1", "op": "issue_invoice",
		"approval_url": "https://core.example/approvals/apv_r1", "approver_role": "owner"})
	if code := deliver(e, tenant.Slug, body, sign(body, "inv_whsec_a", time.Now())); code != http.StatusInternalServerError {
		t.Fatalf("failed handler answered %d, want 500 so the core retries", code)
	}
	if code := deliver(e, tenant.Slug, body, sign(body, "inv_whsec_a", time.Now())); code != http.StatusOK {
		t.Fatalf("retry: %d", code)
	}
	if len(e.cards.created) != 1 || len(e.notifier.dms) != 1 {
		t.Fatalf("after retry: cards %d, DMs %d; want 1 and 1", len(e.cards.created), len(e.notifier.dms))
	}
}

// A failed card close must be retried by the core's redelivery, and the
// requester told exactly once.
func TestFailedCloseIsRetriedAndToldOnce(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	seller := newUser(t, e, tenant.ID, "U_SELLER", "Test Seller")
	owner := newUser(t, e, tenant.ID, "U_OWNER", "Test Owner")
	connect(t, e, tenant.ID, owner.ID, e.core.srv.URL, "inv_key_a", "inv_whsec_a", "U_OWNER")
	e.core.on("issue_invoice", http.StatusAccepted, pendingBody)
	e.core.on("list_principals", http.StatusOK, principalsBody("U_OWNER"))
	inv := invocation{TenantID: tenant.ID, UserID: seller.ID, Scope: SessionScope(uuid.New()),
		Identity: Identity{SlackUserID: "U_SELLER", AgentLabel: AgentSlackChat, AgentKind: KindInteractive},
		Channel:  "C_SALES", ThreadTS: "1700000000.000300"}
	e.app.runTool(t.Context(), inv, "invoices_issue", json.RawMessage(`{"invoice_id":"inv_9"}`))
	if len(e.cards.ids) != 1 {
		t.Fatalf("cards = %d", len(e.cards.ids))
	}

	e.cards.failCloses = 1
	decided := eventBody(t, "approval.decided", map[string]any{"approval_id": "apv_77", "status": "rejected"})
	if code := deliver(e, tenant.Slug, decided, sign(decided, "inv_whsec_a", time.Now())); code != http.StatusInternalServerError {
		t.Fatalf("failed close answered %d, want 500", code)
	}
	if code := deliver(e, tenant.Slug, decided, sign(decided, "inv_whsec_a", time.Now())); code != http.StatusOK {
		t.Fatalf("retry: %d", code)
	}
	if _, closed := e.cards.closed[e.cards.ids[0]]; !closed {
		t.Fatal("the retry did not close the card")
	}
	if len(e.notifier.posts) != 1 || !strings.Contains(e.notifier.posts[0], "rejected") {
		t.Fatalf("thread posts = %v, want one", e.notifier.posts)
	}
}

// A decision delivered before its request leaves nothing to post later.
func TestDecisionBeforeRequestPostsNoCard(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	owner := newUser(t, e, tenant.ID, "U_OWNER", "Test Owner")
	connect(t, e, tenant.ID, owner.ID, e.core.srv.URL, "inv_key_a", "inv_whsec_a", "U_OWNER")
	e.core.on("list_principals", http.StatusOK, principalsBody("U_OWNER"))

	decided := eventBody(t, "approval.decided", map[string]any{"approval_id": "apv_o1", "status": "approved"})
	requested := eventBody(t, "approval.requested", map[string]any{"approval_id": "apv_o1", "op": "issue_invoice",
		"approval_url": "https://core.example/approvals/apv_o1", "approver_role": "owner"})
	for _, b := range [][]byte{decided, requested} {
		if code := deliver(e, tenant.Slug, b, sign(b, "inv_whsec_a", time.Now())); code != http.StatusOK {
			t.Fatalf("delivery: %d", code)
		}
	}
	if len(e.cards.created) != 0 || len(e.notifier.dms) != 0 {
		t.Fatalf("a settled approval got a card (%d) or DM (%d)", len(e.cards.created), len(e.notifier.dms))
	}
}

// The approval card expires when the approval does in the core.
func TestApprovalCardExpiresWithTheApproval(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	owner := newUser(t, e, tenant.ID, "U_OWNER", "Test Owner")
	connect(t, e, tenant.ID, owner.ID, e.core.srv.URL, "inv_key_a", "inv_whsec_a", "U_OWNER")
	e.core.on("list_principals", http.StatusOK, principalsBody("U_OWNER"))
	expires := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	body := eventBody(t, "approval.requested", map[string]any{"approval_id": "apv_x1", "op": "issue_invoice",
		"approval_url": "https://core.example/approvals/apv_x1", "approver_role": "owner",
		"expires_at": expires.Format(time.RFC3339)})
	if code := deliver(e, tenant.Slug, body, sign(body, "inv_whsec_a", time.Now())); code != http.StatusOK {
		t.Fatalf("delivery: %d", code)
	}
	if len(e.cards.created) != 1 || e.cards.created[0].ExpiresAt == nil || !e.cards.created[0].ExpiresAt.Equal(expires) {
		t.Fatalf("cards = %+v, want one expiring at %v", e.cards.created, expires)
	}
}

// The core hangs up after 10 seconds; the handler must finish its work
// rather than die with the request.
func TestWebhookOutlivesTheRequest(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	owner := newUser(t, e, tenant.ID, "U_OWNER", "Test Owner")
	connect(t, e, tenant.ID, owner.ID, e.core.srv.URL, "inv_key_a", "inv_whsec_a", "U_OWNER")
	e.core.on("list_principals", http.StatusOK, principalsBody("U_OWNER"))
	body := eventBody(t, "approval.requested", map[string]any{"approval_id": "apv_c1", "op": "issue_invoice",
		"approval_url": "https://core.example/approvals/apv_c1", "approver_role": "owner"})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/"+tenant.Slug+"/apps/invoices/webhook", bytes.NewReader(body))
	r.SetPathValue("slug", tenant.Slug)
	r.Header.Set(headerSignature, sign(body, "inv_whsec_a", time.Now()))
	w := httptest.NewRecorder()
	e.app.handleWebhook(w, r)
	if w.Code != http.StatusOK || len(e.cards.created) != 1 || e.cards.created[0].UserIDs[0] != owner.ID {
		t.Fatalf("code %d, cards %+v", w.Code, e.cards.created)
	}
}
