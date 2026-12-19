package anthropickey

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/integrations"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

func TestSetKey_ValidatedEncryptedAndUsedForEveryCallAfter(t *testing.T) {
	w := newWorld(t)

	// Warm the cache with "no key": the save below must invalidate it.
	if got := w.keyUsed(); got.Source != anthropic.KeySourceGlobal {
		t.Fatalf("before a key is set, calls should be global: %+v", got)
	}

	link := w.setupURL()
	// A subscription token is refused, citing the terms, without asking
	// Anthropic and without using up the link.
	page := w.submit(link, oauthToken)
	if !strings.Contains(page, "Anthropic&#39;s terms") && !strings.Contains(page, "Anthropic's terms") {
		t.Fatalf("an sk-ant-oat token should be refused citing Anthropic's terms; page:\n%s", page)
	}
	if n := w.api.saw("/v1/models " + oauthToken); n != 0 {
		t.Errorf("the subscription token was sent to Anthropic %d times", n)
	}
	// A key Anthropic rejects is refused by the live check.
	if page := w.submit(link, deadKey); !strings.Contains(page, "did not accept that key") {
		t.Fatalf("a key Anthropic rejects should be refused; page:\n%s", page)
	}
	if page := w.submit(link, "sk-proj-not-anthropic-1234"); !strings.Contains(page, "start with sk-ant-") {
		t.Fatalf("a non-Anthropic key should be refused; page:\n%s", page)
	}
	if _, found := w.storedRow(); found {
		t.Fatal("nothing may be stored while validation fails")
	}

	// A working sk-ant-usr key is accepted on the same link.
	if page := w.submit(link, goodKey); !strings.Contains(page, "connected and ready") {
		t.Fatalf("a working key should be saved; page:\n%s", page)
	}
	if n := w.api.saw("/v1/models " + goodKey); n != 1 {
		t.Errorf("the key should be checked once with GET /v1/models, was %d", n)
	}
	row, found := w.storedRow()
	if !found {
		t.Fatal("the key was not stored")
	}
	ciphertext, config := row.ciphertext, row.config
	if ciphertext == "" || strings.Contains(ciphertext, goodKey) {
		t.Error("the key must be stored encrypted")
	}
	if plain, err := w.enc.Decrypt(ciphertext); err != nil || plain != goodKey {
		t.Errorf("stored ciphertext should decrypt to the key: %v", err)
	}
	if config[llmkeys.ConfigKeySuffix] != "7777" || len(config) != 1 {
		t.Errorf("the non-secret config should hold only the suffix: %v", config)
	}

	// No Invalidate here: the form's save did it, so the very next call
	// uses the tenant's key despite the cached "no key" from above.
	if got := w.keyUsed(); got.Source != anthropic.KeySourceTenant || got.Suffix != "7777" {
		t.Fatalf("after saving, calls should use the tenant's key: %+v", got)
	}
	if n := w.api.saw("/v1/messages " + goodKey); n != 1 {
		t.Errorf("the model call should carry the tenant's key (saw %d)", n)
	}

	// The used link is dead; replacing the key takes a new one, asks for
	// the key again, and takes effect at once.
	if page := w.submit(link, secondKey); !strings.Contains(page, "already been used") {
		t.Errorf("a setup link works once; page:\n%s", page)
	}
	// The update form asks for the key again (the framework's default
	// hides secrets on update, which would leave nothing to submit).
	replaceLink := w.setupURL()
	rec := httptest.NewRecorder()
	w.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, replaceLink, nil))
	if form := rec.Body.String(); !strings.Contains(form, `name="api_key"`) || strings.Contains(form, "Credentials aren't shown") ||
		strings.Contains(form, "7777") {
		t.Errorf("the update form should ask for the key again and show nothing of the old one:\n%s", form)
	}
	if page := w.submit(replaceLink, ""); !strings.Contains(page, "API key is required") {
		t.Errorf("replacing with a blank key should be refused; page:\n%s", page)
	}
	if page := w.submit(replaceLink, secondKey); !strings.Contains(page, "connected and ready") {
		t.Fatalf("replacing the key failed; page:\n%s", page)
	}
	if got := w.keyUsed(); got.Suffix != "8888" {
		t.Fatalf("after replacing, calls should use the new key: %+v", got)
	}
	w.noKeyInLogs(goodKey, secondKey, oauthToken, deadKey)
}

func TestTools_AdminOnlyOnBothSurfaces(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{toolSetKey, toolKeyStatus, toolClearKey} {
		if _, err := w.agentTool(w.member, name); err == nil {
			t.Errorf("agent surface: %s should not exist for a non-admin", name)
		}
		if out, isErr := w.mcpTool(w.member, name); !isErr || !strings.Contains(out, "admin") {
			t.Errorf("MCP: %s should refuse a non-admin, got %q", name, out)
		}
	}
	if got := len(w.pendingCards()); got != 0 {
		t.Errorf("a refused clear must not file a card (found %d)", got)
	}
	// The link itself is admin-only too, whoever asks for it.
	if _, err := integrations.MintSetupURL(w.ctx, w.member, llmkeys.Provider, llmkeys.AuthType); !errors.Is(err, services.ErrForbidden) {
		t.Errorf("MintSetupURL for a non-admin: err = %v, want ErrForbidden", err)
	}
}

func TestSetKeyAndStatus_SameOnBothSurfaces_AndNeverShowTheKey(t *testing.T) {
	w := newWorld(t)

	agentOut, err := w.agentTool(w.admin, toolKeyStatus)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	mcpOut, isErr := w.mcpTool(w.admin, toolKeyStatus)
	if isErr || mcpOut != agentOut.Output || !strings.Contains(mcpOut, "source: global") {
		t.Fatalf("status with no key should match on both surfaces and say global:\nagent: %s\nmcp:   %s", agentOut.Output, mcpOut)
	}

	// set_anthropic_key hands back a setup link on both surfaces, and
	// takes no key argument at all.
	setOut, isErr := w.mcpTool(w.admin, toolSetKey)
	if isErr || !strings.Contains(setOut, "http://kit.test/"+w.tenant.Slug+"/integrations/setup?token=") {
		t.Fatalf("MCP set_anthropic_key should return the setup link, got %q", setOut)
	}
	for _, meta := range keyTools {
		if props, _ := meta.Schema["properties"].(map[string]any); len(props) != 0 {
			t.Errorf("%s must take no arguments (a key must never pass through chat or MCP): %v", meta.Name, props)
		}
	}

	w.setKey(goodKey)
	agentOut, err = w.agentTool(w.admin, toolKeyStatus)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	mcpOut, _ = w.mcpTool(w.admin, toolKeyStatus)
	if mcpOut != agentOut.Output {
		t.Errorf("status differs between surfaces:\nagent: %s\nmcp:   %s", agentOut.Output, mcpOut)
	}
	if !strings.Contains(mcpOut, "source: tenant") || !strings.Contains(mcpOut, "…7777") {
		t.Errorf("status should give the source and the suffix: %s", mcpOut)
	}
	if strings.Contains(mcpOut, goodKey) || strings.Contains(mcpOut, goodKey[:20]) {
		t.Errorf("status leaked the key: %s", mcpOut)
	}
}

func TestClearKey_IsGatedAndTheToolHandlerIsTheOnlyWayToTheDelete(t *testing.T) {
	w := newWorld(t)
	w.setKey(goodKey)
	row, _ := w.storedRow()
	rowID := row.id
	stillSet := func(when string) {
		t.Helper()
		if _, found := w.storedRow(); !found {
			t.Fatalf("%s: the key was deleted", when)
		}
	}

	policies := tools.NewRegistry(w.ctx, &services.Caller{TenantID: w.tenant.ID, IsAdmin: true}, false).Policies()
	if policies[toolClearKey] != tools.PolicyGate {
		t.Fatalf("%s policy = %q, want gate", toolClearKey, policies[toolClearKey])
	}

	// Every way around the tool is refused.
	if err := integrations.DeleteIntegrationForCaller(w.ctx, w.admin, rowID); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
		t.Fatalf("the console's generic delete: err = %v, want ErrClearNeedsApproval", err)
	}
	stillSet("console delete")
	if err := models.DeleteIntegration(w.ctx, w.pool, w.tenant.ID, rowID, w.admin.UserID, true); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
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

func TestRejectedKey_AdminsGetABriefing(t *testing.T) {
	w := newWorld(t)
	// Stored directly: the setup form would refuse a key Anthropic rejects,
	// and this is a key revoked after it was saved.
	ciphertext, err := w.enc.Encrypt(deadKey)
	if err != nil {
		t.Fatal(err)
	}
	p, err := models.CreatePendingIntegration(w.ctx, w.pool, w.tenant.ID, w.admin.UserID, llmkeys.Provider, llmkeys.AuthType, nil, 60e9)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := models.CompletePendingIntegration(w.ctx, w.pool, w.tenant.ID, p.ID, nil, &ciphertext, nil,
		map[string]any{llmkeys.ConfigKeySuffix: "9999"}); err != nil {
		t.Fatal(err)
	}
	llmkeys.Invalidate(w.tenant.ID)

	for range 2 {
		_, err = w.llm.CreateMessage(llmkeys.Stamp(w.ctx, w.pool, w.enc, w.tenant.ID), &anthropic.Request{Model: "m", MaxTokens: 1})
		var rej *anthropic.KeyRejectedError
		if !errors.As(err, &rej) {
			t.Fatalf("err = %v, want KeyRejectedError", err)
		}
	}
	if n := w.api.saw("/v1/messages " + globalKey); n != 0 {
		t.Fatalf("the call fell back to the global key %d times", n)
	}

	var titles []string
	rows, err := w.pool.Query(w.ctx, `
		SELECT c.title FROM app_cards c
		WHERE c.tenant_id = $1 AND c.kind = 'briefing'
		  AND EXISTS (SELECT 1 FROM app_card_scopes cs
			JOIN scopes s ON s.id = cs.scope_id AND s.tenant_id = cs.tenant_id
			JOIN roles r ON r.id = s.role_id AND r.tenant_id = s.tenant_id
			WHERE cs.tenant_id = c.tenant_id AND cs.card_id = c.id AND r.name = 'admin')`, w.tenant.ID)
	if err != nil {
		t.Fatalf("listing briefings: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			t.Fatal(err)
		}
		titles = append(titles, title)
	}
	if len(titles) != 1 || !strings.Contains(titles[0], "rejected") {
		t.Fatalf("the admins should get exactly one briefing about the rejected key, got %v", titles)
	}
	status, _ := w.mcpTool(w.admin, toolKeyStatus)
	if !strings.Contains(status, "REJECTED") || !strings.Contains(status, "…9999") {
		t.Errorf("status should say the key was rejected: %s", status)
	}
	w.noKeyInLogs(deadKey)
}
