package anthropickey

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/integrations"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
)

func TestClearKey_IsGatedAndTheToolHandlerIsTheOnlyWayToTheDelete(t *testing.T) {
	w := newWorld(t)
	w.setKey(goodKey)
	row, _ := w.storedRow()
	stillSet := func(when string) {
		t.Helper()
		if _, found := w.storedRow(); !found {
			t.Fatalf("%s: the key was deleted", when)
		}
	}

	reg := tools.NewRegistry(w.ctx, &services.Caller{TenantID: w.tenant.ID, IsAdmin: true}, false)
	if !reg.OwnCardTools()[toolClearKey] {
		t.Fatalf("%s is not among the tools only their own card may approve", toolClearKey)
	}
	policies := reg.Policies()
	if policies[toolClearKey] != tools.PolicyGate {
		t.Fatalf("%s policy = %q, want gate", toolClearKey, policies[toolClearKey])
	}

	// Every way around the tool is refused.
	if err := models.DeleteIntegration(w.ctx, w.pool, w.tenant.ID, row.id, w.admin.UserID, true); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
		t.Fatalf("models.DeleteIntegration: err = %v, want ErrClearNeedsApproval", err)
	}
	stillSet("direct model delete")
	if _, err := instance.clearKey(w.ctx, w.admin); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
		t.Fatalf("the handler body without an approval token: err = %v, want ErrClearNeedsApproval", err)
	}
	stillSet("handler without approval")

	// MCP: files an approval card and deletes nothing.
	out, isErr := w.mcpTool(w.admin, toolClearKey)
	if isErr || !strings.HasPrefix(out, tools.HaltedPrefix) {
		t.Fatalf("MCP clear should halt for approval, got %q", out)
	}
	stillSet("MCP clear")
	mcpCards := w.pendingCards()
	if len(mcpCards) != 1 {
		t.Fatalf("MCP clear should file one approval card, found %d", len(mcpCards))
	}

	// Agent surface: the registry intercepts the call into a card.
	res, err := w.agentTool(w.admin, toolClearKey)
	if err != nil || !res.Halted {
		t.Fatalf("agent clear should halt for approval: %+v, %v", res, err)
	}
	stillSet("agent clear")
	all := w.pendingCards()
	if len(all) != 2 {
		t.Fatalf("want 2 pending cards (one per surface), found %d", len(all))
	}
	// Only admins manage the key, so only admins are shown the cards.
	for _, id := range all {
		if roles, tenantWide := w.cardRoles(id); tenantWide || len(roles) != 1 || roles[0] != models.RoleAdmin {
			t.Errorf("card %s is scoped to roles %v (tenant-wide %v), want admin only", id, roles, tenantWide)
		}
	}
	if got := w.keyUsed(); got.Source != anthropic.KeySourceTenant {
		t.Fatalf("until approval the tenant's key is still in use: %+v", got)
	}

	// A non-admin can't approve it into happening.
	cardSvc := cards.ServiceForGating()
	_, _ = cardSvc.ResolveDecision(w.ctx, w.member, mcpCards[0], "approve", nil)
	stillSet("approval by a non-admin")

	// An admin approves the MCP-filed card: the delete runs through the
	// registry and the tool handler, and calls fall back to global at once.
	if _, err := cardSvc.ResolveDecision(w.ctx, w.admin, mcpCards[0], "approve", nil); err != nil {
		t.Fatalf("approving the card: %v", err)
	}
	if _, found := w.storedRow(); found {
		t.Fatal("approving the card should delete the key")
	}
	if got := w.keyUsed(); got.Source != anthropic.KeySourceGlobal {
		t.Fatalf("after clearing, calls should be global: %+v", got)
	}
	status, _ := w.mcpTool(w.admin, toolKeyStatus)
	if !strings.Contains(status, "source: global") {
		t.Errorf("status after clearing: %s", status)
	}
	w.noKeyInLogs(goodKey)
}

// An approval token is easy to make (approval.Mint and WithToken are
// exported), so the delete does not trust one. It wants the token of this
// tenant's own clear_anthropic_key card, while that card is being
// resolved. Each near miss below is refused, through the registry and
// the tool handler exactly as an approved call would arrive.
func TestClearKey_AForgedApprovalDeletesNothing(t *testing.T) {
	w := newWorld(t)
	w.setKey(goodKey)
	row, _ := w.storedRow()
	// A real, still-pending card for the right tool and tenant.
	if out, isErr := w.mcpTool(w.admin, toolClearKey); isErr {
		t.Fatalf("filing the card: %s", out)
	}
	cardID := w.pendingCards()[0]

	attempt := func(name string, tok approval.Token) {
		t.Helper()
		ctx := approval.WithToken(w.ctx, tok)
		// Through the registry: the token gets the call past the gate and
		// into the handler, as it is designed to.
		user, _ := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, w.admin.UserID)
		reg := tools.NewRegistry(ctx, w.admin, false)
		res, err := reg.ExecuteWithResult(&tools.ExecContext{Ctx: ctx, Pool: w.pool, Tenant: w.tenant, User: user},
			toolClearKey, json.RawMessage(`{}`))
		if err == nil && !strings.Contains(res.Output, "needs approval") {
			t.Errorf("%s: the tool ran: %+v", name, res)
		}
		// And straight at the layers underneath.
		if _, err := llmkeys.Clear(ctx, w.pool, w.tenant.ID, w.admin.UserID, true); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
			t.Errorf("%s: llmkeys.Clear: err = %v, want ErrClearNeedsApproval", name, err)
		}
		if err := models.DeleteIntegration(ctx, w.pool, w.tenant.ID, row.id, w.admin.UserID, true); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
			t.Errorf("%s: models.DeleteIntegration: err = %v, want ErrClearNeedsApproval", name, err)
		}
		if _, found := w.storedRow(); !found {
			t.Fatalf("%s: the key was deleted", name)
		}
	}
	setCard := func(state string, token *uuid.UUID, toolName string) {
		t.Helper()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`UPDATE app_cards SET state = $3 WHERE tenant_id = $1 AND id = $2`, []any{w.tenant.ID, cardID, state}},
			{`UPDATE app_card_decisions SET resolve_token = $3, resolved_option_id = 'approve' WHERE tenant_id = $1 AND card_id = $2`,
				[]any{w.tenant.ID, cardID, token}},
			{`UPDATE app_card_decision_options SET tool_name = $3 WHERE tenant_id = $1 AND card_id = $2 AND option_id = 'approve'`,
				[]any{w.tenant.ID, cardID, toolName}},
		} {
			if _, err := w.pool.Exec(w.ctx, q.sql, q.args...); err != nil {
				t.Fatalf("arranging the card: %v", err)
			}
		}
	}
	token := uuid.New()

	attempt("a token for a card that doesn't exist", approval.Mint(uuid.New(), uuid.New()))
	attempt("a token naming the real card, which nobody has approved", approval.Mint(cardID, uuid.New()))
	setCard(string(cards.CardStateResolving), &token, toolClearKey)
	attempt("the card is being resolved, but with a different token", approval.Mint(cardID, uuid.New()))
	setCard(string(cards.CardStateResolving), &token, "send_email")
	attempt("a card being resolved for some other gated tool", approval.Mint(cardID, token))
	setCard(string(cards.CardStatePending), &token, toolClearKey)
	attempt("the right card and token, but the card is not being resolved", approval.Mint(cardID, token))

	// Another tenant's genuine approval doesn't open this tenant's key.
	other, err := models.UpsertTenant(w.ctx, w.pool, "T_akey_other_"+uuid.NewString(), "akey-other", "encrypted-placeholder",
		models.SanitizeSlug("akey-other-"+uuid.NewString(), "T"), nil, nil)
	if err != nil {
		t.Fatalf("creating another tenant: %v", err)
	}
	t.Cleanup(func() { _, _ = w.pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", other.ID) })
	otherCard, otherToken := uuid.New(), uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO app_cards (id, tenant_id, kind, title, state) VALUES ($1, $2, 'decision', 'Remove the key?', 'resolving')`,
			[]any{otherCard, other.ID}},
		{`INSERT INTO app_card_decisions (card_id, tenant_id, is_gate_artifact, resolved_option_id, resolve_token)
		  VALUES ($1, $2, true, 'approve', $3)`, []any{otherCard, other.ID, otherToken}},
		{`INSERT INTO app_card_decision_options (card_id, tenant_id, option_id, sort_order, label, tool_name)
		  VALUES ($1, $2, 'approve', 0, 'Remove key', $3)`, []any{otherCard, other.ID, toolClearKey}},
	} {
		if _, err := w.pool.Exec(w.ctx, q.sql, q.args...); err != nil {
			t.Fatalf("writing the other tenant's card: %v", err)
		}
	}
	attempt("another tenant's approved clear card", approval.Mint(otherCard, otherToken))

	// The state a real approval produces is the one that opens it.
	setCard(string(cards.CardStateResolving), &token, toolClearKey)
	removed, err := llmkeys.Clear(approval.WithToken(w.ctx, approval.Mint(cardID, token)), w.pool, w.tenant.ID, w.admin.UserID, true)
	if err != nil || !removed {
		t.Fatalf("the real card's own token should clear the key: %v, %v", removed, err)
	}
}

// The console's Disconnect button is how an admin gets rid of a key when
// Kit can't be asked (a rejected key means no model call, so no chat). It
// files the same approval card and deletes nothing itself.
func TestConsoleDisconnect_FilesTheApprovalCardInsteadOfDeleting(t *testing.T) {
	w := newWorld(t)
	w.setKey(goodKey)
	row, _ := w.storedRow()

	// Not for a non-admin, through the route or under it.
	if rec := w.consoleDelete(w.member, row.id); rec.Code != http.StatusForbidden {
		t.Fatalf("a member pressing Disconnect: %d %s, want 403", rec.Code, rec.Body)
	}
	if err := integrations.DeleteIntegrationForCaller(w.ctx, w.member, row.id); !errors.Is(err, models.ErrIntegrationForbidden) {
		t.Fatalf("a member's delete: err = %v, want ErrIntegrationForbidden", err)
	}
	if n := len(w.pendingCards()); n != 0 {
		t.Fatalf("a refused Disconnect filed %d cards", n)
	}

	rec := w.consoleDelete(w.admin, row.id)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("an admin pressing Disconnect: %d %s, want 202", rec.Code, rec.Body)
	}
	var body struct {
		Queued  bool   `json:"queued"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !body.Queued || !strings.Contains(body.Message, "approval") {
		t.Fatalf("the reply should say approval is needed: %s", rec.Body)
	}
	if _, found := w.storedRow(); !found {
		t.Fatal("Disconnect deleted the key without approval")
	}
	filed := w.pendingCards()
	if len(filed) != 1 {
		t.Fatalf("Disconnect should file one approval card, found %d", len(filed))
	}
	if roles, tenantWide := w.cardRoles(filed[0]); tenantWide || len(roles) != 1 || roles[0] != models.RoleAdmin {
		t.Errorf("the card is scoped to roles %v (tenant-wide %v), want admin only", roles, tenantWide)
	}
	if n := w.api.saw("/v1/messages "+goodKey) + w.api.saw("/v1/messages "+globalKey); n != 0 {
		t.Errorf("Disconnect made %d model calls; it has to work when the key is dead", n)
	}

	// Approving that card is what removes the key.
	if _, err := cards.ServiceForGating().ResolveDecision(w.ctx, w.admin, filed[0], "approve", nil); err != nil {
		t.Fatalf("approving the card: %v", err)
	}
	if _, found := w.storedRow(); found {
		t.Fatal("approving the card should delete the key")
	}
	if got := w.keyUsed(); got.Source != anthropic.KeySourceGlobal {
		t.Fatalf("after clearing, calls should be global: %+v", got)
	}
}
