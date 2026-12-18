package invoices

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const pendingBody = `{"error":{"code":"pending_approval","message":"This needs approval: the invoice exceeds the sales limit.",` +
	`"remedy":"wait_for_approval","approval_id":"apv_77","approval_url":"https://core.example/approvals/apv_77",` +
	`"approver_role":"owner","on_approve":"execute","expires_at":"2025-01-01T00:00:00Z"}}`

// principalsBody names the owner with a Slack identity, as list_principals does.
func principalsBody(ownerSlack string) string {
	return ok(`{"principals":[` +
		`{"id":"prn_owner","name":"Test Owner","role":"owner","status":"active","identities":[{"provider":"slack","subject":"` + ownerSlack + `"}]},` +
		`{"id":"prn_sales","name":"Test Seller","role":"sales","status":"active","identities":[{"provider":"slack","subject":"U_SELLER"}]}]}`)
}

func TestPendingApprovalPostsCardForApprover(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	seller := newUser(t, e, tenant.ID, "U_SELLER", "Test Seller")
	owner := newUser(t, e, tenant.ID, "U_OWNER", "Test Owner")
	connect(t, e, tenant.ID, owner.ID, e.core.srv.URL, "inv_key_tenant_a", "inv_whsec_a", "U_OWNER")
	e.core.on("issue_invoice", http.StatusAccepted, pendingBody)
	e.core.on("list_principals", http.StatusOK, principalsBody("U_OWNER"))

	inv := invocation{TenantID: tenant.ID, UserID: seller.ID, Scope: SessionScope(uuid.New()),
		Identity: Identity{SlackUserID: "U_SELLER", AgentLabel: AgentSlackChat, AgentKind: KindInteractive},
		Channel:  "C_SALES", ThreadTS: "1700000000.000100"}
	input := json.RawMessage(`{"invoice_id":"inv_9"}`)
	first := e.app.runTool(context.Background(), inv, "invoices_issue", input)
	second := e.app.runTool(context.Background(), inv, "invoices_issue", input)

	for _, out := range []outcome{first, second} {
		if out.Failed || !strings.Contains(out.Text, "PENDING APPROVAL") ||
			!strings.Contains(out.Text, "https://core.example/approvals/apv_77") || !strings.Contains(out.Text, "Test Owner") {
			t.Fatalf("tool text = %q", out.Text)
		}
	}
	if len(e.cards.created) != 1 {
		t.Fatalf("cards created = %d, want exactly 1 for one approval", len(e.cards.created))
	}
	card := e.cards.created[0]
	if !strings.Contains(card.Body, "(https://core.example/approvals/apv_77)") || len(card.UserIDs) != 1 || card.UserIDs[0] != owner.ID {
		t.Fatalf("card = %+v", card)
	}
	if len(e.notifier.dms) != 1 || !strings.HasPrefix(e.notifier.dms[0], "U_OWNER: ") ||
		!strings.Contains(e.notifier.dms[0], "<https://core.example/approvals/apv_77|") {
		t.Fatalf("DMs = %v", e.notifier.dms)
	}
	issues := e.core.callsTo("issue_invoice")
	if len(issues) != 2 || issues[0].Header.Get("Idempotency-Key") == "" ||
		issues[0].Header.Get("Idempotency-Key") != issues[1].Header.Get("Idempotency-Key") {
		t.Fatalf("issue calls did not share one idempotency key")
	}
	if issues[0].Header.Get("Invoices-Acting-User") != "U_SELLER" {
		t.Fatalf("acted as %q", issues[0].Header.Get("Invoices-Acting-User"))
	}
	if _, has := issues[0].Body["request_ref"]; has {
		t.Fatal("request_ref leaked to the core")
	}
}

func TestDenialIsRelayedNotRetried(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	seller := newUser(t, e, tenant.ID, "U_SELLER", "Test Seller")
	connect(t, e, tenant.ID, seller.ID, e.core.srv.URL, "inv_key_tenant_a", "", "")
	e.core.on("void_invoice", http.StatusForbidden, `{}`) // not a Kit tool; must never be called
	e.core.on("record_payment", http.StatusForbidden, `{"error":{"code":"integration_ceiling",`+
		`"message":"Kit may not record payments.","remedy":"ask_owner","denied_by":"integration_ceiling"}}`)

	inv := invocation{TenantID: tenant.ID, UserID: seller.ID, Scope: SessionScope(uuid.New()),
		Identity: Identity{SlackUserID: "U_SELLER", AgentLabel: AgentSlackChat, AgentKind: KindInteractive}}
	out := e.app.runTool(context.Background(), inv, "invoices_record_payment",
		json.RawMessage(`{"customer_id":"cus_1","method":"check","amount_cents":12500,"reference":"1001"}`))
	if !out.Failed {
		t.Fatalf("a denial reported success: %q", out.Text)
	}
	for _, want := range []string{"integration_ceiling", "ask_owner", "only the business owner", "Do not retry"} {
		if !strings.Contains(out.Text, want) {
			t.Errorf("text missing %q:\n%s", want, out.Text)
		}
	}
	if n := len(e.core.callsTo("record_payment")); n != 1 {
		t.Fatalf("record_payment calls = %d", n)
	}
	if len(e.cards.created) != 0 {
		t.Fatal("a denial posted an approval card")
	}
}

func TestToolsNeedAConnectedCore(t *testing.T) {
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	u := newUser(t, e, tenant.ID, "U_SOMEONE", "Test Person")
	inv := invocation{TenantID: tenant.ID, UserID: u.ID, Identity: Identity{SlackUserID: "U_SOMEONE"}}
	out := e.app.runTool(context.Background(), inv, "invoices_attention", nil)
	if !out.Failed || !strings.Contains(out.Text, "isn't connected") {
		t.Fatalf("out = %+v", out)
	}
	noIdentity := e.app.runTool(context.Background(), invocation{TenantID: tenant.ID}, "invoices_attention", nil)
	if !noIdentity.Failed || len(e.core.calls) != 0 {
		t.Fatalf("a caller without a Slack identity reached the core: %+v", noIdentity)
	}
}

func TestConfigIsolatedPerTenant(t *testing.T) {
	e := newTestEnv(t)
	a, b, c := newTenant(t, e), newTenant(t, e), newTenant(t, e)
	ua := newUser(t, e, a.ID, "U_A", "Admin A")
	ub := newUser(t, e, b.ID, "U_B", "Admin B")
	connect(t, e, a.ID, ua.ID, "https://core-a.example", "inv_key_a", "inv_whsec_a", "U_A")
	connect(t, e, b.ID, ub.ID, "https://core-b.example", "inv_key_b", "inv_whsec_b", "U_B")

	ctx := context.Background()
	ca, err := e.app.LoadConfig(ctx, a.ID)
	if err != nil || ca.APIKey != "inv_key_a" || ca.WebhookSecret != "inv_whsec_a" || ca.BaseURL != "https://core-a.example" {
		t.Fatalf("tenant A config = %+v, %v", ca, err)
	}
	cb, err := e.app.LoadConfig(ctx, b.ID)
	if err != nil || cb.APIKey != "inv_key_b" || cb.OwnerSlackUserID != "U_B" {
		t.Fatalf("tenant B config = %+v, %v", cb, err)
	}
	if _, err := e.app.LoadConfig(ctx, c.ID); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("unconnected tenant: err = %v", err)
	}
	var stored string
	_ = e.app.pool.QueryRow(ctx, `SELECT primary_token FROM integrations WHERE tenant_id = $1 AND provider = $2`,
		a.ID, Provider).Scan(&stored)
	if stored == "" || strings.Contains(stored, "inv_key_a") {
		t.Fatalf("API key not encrypted at rest: %q", stored)
	}
}
