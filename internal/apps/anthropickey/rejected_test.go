package anthropickey

import (
	"errors"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
)

// storeDirect saves a key without the setup form, which would refuse one
// Anthropic rejects: this is a key revoked after it was saved.
func (w *world) storeDirect(key string) {
	w.t.Helper()
	ciphertext, err := w.enc.Encrypt(key)
	if err != nil {
		w.t.Fatal(err)
	}
	p, err := models.CreatePendingIntegration(w.ctx, w.pool, w.tenant.ID, w.admin.UserID, llmkeys.Provider, llmkeys.AuthType, nil, 60e9)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := models.CompletePendingIntegration(w.ctx, w.pool, w.tenant.ID, p.ID, nil, &ciphertext, nil,
		map[string]any{llmkeys.ConfigKeySuffix: anthropic.KeySuffix(key)}); err != nil {
		w.t.Fatal(err)
	}
	llmkeys.Invalidate(w.tenant.ID)
}

// adminBriefings returns the body of every briefing scoped to the admin role.
func (w *world) adminBriefings() []string {
	w.t.Helper()
	llmkeys.Wait()
	rows, err := w.pool.Query(w.ctx, `
		SELECT c.title || E'\n' || c.body FROM app_cards c
		WHERE c.tenant_id = $1 AND c.kind = 'briefing'
		  AND EXISTS (SELECT 1 FROM app_card_scopes cs
			JOIN scopes s ON s.id = cs.scope_id AND s.tenant_id = cs.tenant_id
			JOIN roles r ON r.id = s.role_id AND r.tenant_id = s.tenant_id
			WHERE cs.tenant_id = c.tenant_id AND cs.card_id = c.id AND r.name = 'admin')
		ORDER BY c.created_at`, w.tenant.ID)
	if err != nil {
		w.t.Fatalf("listing briefings: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			w.t.Fatal(err)
		}
		out = append(out, text)
	}
	return out
}

func TestRejectedKey_AdminsGetABriefingThatSaysWhereToFixIt(t *testing.T) {
	w := newWorld(t)
	w.storeDirect(deadKey)

	for range 2 {
		_, err := w.llm.CreateMessage(llmkeys.Stamp(w.ctx, w.pool, w.enc, w.tenant.ID), &anthropic.Request{Model: "m", MaxTokens: 1})
		var rej *anthropic.KeyRejectedError
		if !errors.As(err, &rej) {
			t.Fatalf("err = %v, want KeyRejectedError", err)
		}
	}
	if n := w.api.saw("/v1/messages " + globalKey); n != 0 {
		t.Fatalf("the call fell back to the global key %d times", n)
	}

	briefings := w.adminBriefings()
	if len(briefings) != 1 || !strings.Contains(briefings[0], "rejected") {
		t.Fatalf("the admins should get exactly one briefing about the rejected key, got %v", briefings)
	}
	// The way out has to work without Kit's chat, which is down for this
	// workspace: the console page, by link.
	wantLink := "http://kit.test/" + w.tenant.Slug + "/web/admin/integrations"
	if !strings.Contains(briefings[0], wantLink) || !strings.Contains(briefings[0], "9999") {
		t.Errorf("the briefing should name the key and link the Integrations page (%s):\n%s", wantLink, briefings[0])
	}
	if strings.Contains(briefings[0], "Ask Kit") || strings.Contains(briefings[0], deadKey) {
		t.Errorf("the briefing sends admins to chat, or shows the key:\n%s", briefings[0])
	}
	status, _ := w.mcpTool(w.admin, toolKeyStatus)
	if !strings.Contains(status, "REJECTED") || !strings.Contains(status, "…9999") {
		t.Errorf("status should say the key was rejected: %s", status)
	}

	// From that page both exits work with the key still dead: Reconnect
	// (the setup form, which only checks the new key) and Disconnect.
	row, _ := w.storedRow()
	if rec := w.consoleDelete(w.admin, row.id); rec.Code != 202 {
		t.Fatalf("Disconnect with a rejected key: %d %s", rec.Code, rec.Body)
	}
	w.setKey(goodKey)
	if got := w.keyUsed(); got.Source != anthropic.KeySourceTenant || got.Suffix != "7777" {
		t.Fatalf("after Reconnect with a working key: %+v", got)
	}
	status, _ = w.mcpTool(w.admin, toolKeyStatus)
	if strings.Contains(status, "REJECTED") {
		t.Errorf("a replaced key should not show as rejected: %s", status)
	}
	w.noKeyInLogs(deadKey, goodKey)
}
