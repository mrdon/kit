package menu

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
)

// A console button that calls the model: "draft a description" on the
// print menu. The request comes in on a session cookie, through the real
// tenant-path, session and capability chain, which is what stamps the
// tenant's Anthropic key. This looks at the key the draft was made on.
func TestConsoleRoute_ModelCallsUseTheTenantsKey(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	enc := llmkeystest.Encryptor(t)
	llmkeystest.Configure(t, pool, enc)
	api := llmkeystest.NewAPI(t)
	api.Reply = "Soft, juicy and bright."
	signer, err := auth.NewSessionSigner("menu-keystamp-secret-with-plenty-of-entropy")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerDescribeRoutes(mux, &App{pool: pool, signer: signer, llm: api.Client()})
	const tenantKey = "sk-ant-fake-tenant-6767"

	// draft presses the button as the admin of a fresh workspace.
	draft := func(withKey bool) {
		t.Helper()
		teamID := "T_menukey_" + uuid.NewString()
		tenant, err := models.UpsertTenant(ctx, pool, teamID, "Menu Key", "enc",
			models.SanitizeSlug("menukey-"+uuid.NewString(), teamID), nil, nil)
		if err != nil {
			t.Fatalf("creating tenant: %v", err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tenant.ID) })
		user, err := models.GetOrCreateUser(ctx, pool, tenant.ID, "U_menu_"+uuid.NewString()[:8], "Menu Admin", "UTC")
		if err != nil {
			t.Fatalf("creating user: %v", err)
		}
		if _, err := models.GetOrCreateRole(ctx, pool, tenant.ID, models.RoleAdmin, "admin"); err != nil {
			t.Fatalf("creating admin role: %v", err)
		}
		if err := models.AssignRole(ctx, pool, tenant.ID, user.ID, models.RoleAdmin); err != nil {
			t.Fatalf("assigning admin: %v", err)
		}
		if withKey {
			llmkeystest.StoreKey(t, pool, enc, tenant.ID, user.ID, tenantKey)
		}
		issued := httptest.NewRecorder()
		if err := signer.Issue(ctx, issued, pool, tenant.ID, user.ID, "/"+tenant.Slug+"/"); err != nil {
			t.Fatalf("issuing session: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/"+tenant.Slug+"/api/menu/print/notes/draft",
			strings.NewReader(`{"name":"Mango Orbit","style":"Hazy IPA","abv":"6.5"}`))
		req.Header.Set(console.CSRFHeader, "1")
		for _, ck := range issued.Result().Cookies() {
			if ck.Name == auth.SessionCookieName && ck.Value != "" {
				req.AddCookie(ck)
			}
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "juicy") {
			t.Fatalf("draft: %d %s", rec.Code, rec.Body)
		}
	}
	noUnstamped := llmkeystest.WatchUnstamped(t)

	draft(true)
	keys := api.Keys()
	if len(keys) != 1 || keys[0] != tenantKey {
		t.Fatalf("the draft for a tenant with its own key sent Anthropic %q, want one call on the tenant's key", keys)
	}
	draft(false)
	keys = api.Keys()
	if len(keys) != 2 || keys[1] != llmkeystest.GlobalKey {
		t.Fatalf("the draft for a tenant without a key sent Anthropic %q, want the second call on the global key", keys)
	}
	noUnstamped()
}
