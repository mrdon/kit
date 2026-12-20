package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/auth/opaquetoken"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
)

// An MCP request arrives with a bearer token. The server's context func
// (auth.InjectCallerFromRequest) turns that into a caller and stamps the
// caller's tenant's Anthropic key; a tool that calls the model then uses
// it. create_job is such a tool: it asks the model which tier the job
// needs. This drives that path and looks at the key Anthropic was sent.
func TestMCPRequest_ToolModelCallsUseTheTenantsKey(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	enc := llmkeystest.Encryptor(t)
	llmkeystest.Configure(t, pool, enc)
	api := llmkeystest.NewAPI(t)
	api.Reply = "haiku"
	svc := services.New(pool, enc, "http://kit.test", nil)
	const tenantKey = "sk-ant-fake-tenant-9494"

	// mcpCall runs create_job as an MCP client of a fresh workspace would.
	mcpCall := func(withKey bool) {
		t.Helper()
		teamID := "T_mcpkey_" + uuid.NewString()
		tenant, err := models.UpsertTenant(ctx, pool, teamID, "mcp-key", "encrypted-placeholder",
			models.SanitizeSlug("mcpkey-"+uuid.NewString(), teamID), nil, nil)
		if err != nil {
			t.Fatalf("creating tenant: %v", err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tenant.ID) })
		user, err := models.GetOrCreateUser(ctx, pool, tenant.ID, "U_mcp_"+uuid.NewString()[:8], "MCP User", "UTC")
		if err != nil {
			t.Fatalf("creating user: %v", err)
		}
		if withKey {
			llmkeystest.StoreKey(t, pool, enc, tenant.ID, user.ID, tenantKey)
		}
		raw, hash, err := opaquetoken.New("kit_")
		if err != nil {
			t.Fatalf("generating token: %v", err)
		}
		if err := models.CreateAPIToken(ctx, pool, models.NewAPIToken{
			TenantID: tenant.ID, UserID: &user.ID, Kind: models.TokenKindMCP, TokenHash: hash, ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatalf("creating api token: %v", err)
		}

		httpReq := httptest.NewRequest(http.MethodPost, "/"+tenant.Slug+"/mcp", nil)
		httpReq.Header.Set("Authorization", "Bearer "+raw)
		reqCtx := auth.InjectCallerFromRequest(httpReq.Context(), pool, httpReq)
		caller := auth.CallerFromContext(reqCtx)
		if caller == nil {
			t.Fatal("the bearer token did not resolve to a caller")
		}
		var req mcplib.CallToolRequest
		req.Params.Name = "create_job"
		req.Params.Arguments = map[string]any{
			"description": "Post the tap list to #general every morning",
			"cron_expr":   "0 9 * * *",
		}
		if _, err := handleMCPCreateTask(reqCtx, req, caller, svc, api.Client()); err != nil {
			t.Fatalf("create_job: %v", err)
		}
	}
	noUnstamped := llmkeystest.WatchUnstamped(t)

	mcpCall(true)
	keys := api.Keys()
	if len(keys) != 1 || keys[0] != tenantKey {
		t.Fatalf("create_job for a tenant with its own key sent Anthropic %q, want one call on the tenant's key", keys)
	}
	mcpCall(false)
	keys = api.Keys()
	if len(keys) != 2 || keys[1] != llmkeystest.GlobalKey {
		t.Fatalf("create_job for a tenant without a key sent Anthropic %q, want the second call on the global key", keys)
	}
	noUnstamped()
}
