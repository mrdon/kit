package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
)

// The kept-file tools over MCP: the same service, the same rules. An
// admin writes a tenant file; a member reads it and may not change it.
func TestFileToolsOverMCP(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	teamID := "T_mcpfiles_" + uuid.NewString()
	tenant, err := models.UpsertTenant(ctx, pool, teamID, "mcp-files", "enc-placeholder",
		models.SanitizeSlug("mcpfiles-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		t.Fatalf("creating tenant: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tenant.ID) })
	person := func(name string, admin bool) *services.Caller {
		u, err := models.GetOrCreateUser(ctx, pool, tenant.ID, "U"+uuid.NewString()[:8], name, "UTC")
		if err != nil {
			t.Fatalf("creating user: %v", err)
		}
		return &services.Caller{Kind: services.CallerUser, TenantID: tenant.ID, UserID: u.ID, IsAdmin: admin}
	}
	admin, member := person("Ada", true), person("Mo", false)
	svc := services.New(pool, nil, "", nil)

	call := func(c *services.Caller, name string, args map[string]any) (string, bool) {
		t.Helper()
		var req mcp.CallToolRequest
		req.Params.Name = name
		req.Params.Arguments = args
		callCtx := ctx
		if c != nil {
			callCtx = auth.WithCaller(ctx, c)
		}
		res, err := fileMCPHandler(name, pool, svc)(callCtx, req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var text strings.Builder
		for _, part := range res.Content {
			if tc, ok := part.(mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		return text.String(), res.IsError
	}

	policy := map[string]any{"scope": "tenant", "path": "policy.md"}
	if out, isErr := call(admin, "put_kept_file", map[string]any{
		"scope": "tenant", "path": "policy.md", "content": "Be kind.", "note": "House rules",
	}); isErr || !strings.Contains(out, "Saved new file policy.md") {
		t.Fatalf("admin put = %q (error %v)", out, isErr)
	}
	if out, isErr := call(member, "list_kept_files", nil); isErr || !strings.Contains(out, "policy.md") || !strings.Contains(out, "House rules") {
		t.Errorf("member list = %q (error %v)", out, isErr)
	}
	if out, isErr := call(member, "get_kept_file", policy); isErr || !strings.Contains(out, "Be kind.") {
		t.Errorf("member get = %q (error %v)", out, isErr)
	}
	if out, isErr := call(member, "get_file_history", policy); isErr || !strings.Contains(out, "policy.md") {
		t.Errorf("member history = %q (error %v)", out, isErr)
	}
	if out, isErr := call(member, "put_kept_file", map[string]any{"scope": "tenant", "path": "policy.md", "content": "Anything goes."}); !isErr {
		t.Errorf("a member overwrote a tenant file: %q", out)
	}
	if out, isErr := call(member, "delete_kept_file", policy); !isErr {
		t.Errorf("a member deleted a tenant file: %q", out)
	}
	if out, isErr := call(nil, "list_kept_files", nil); !isErr {
		t.Errorf("an unauthenticated call listed files: %q", out)
	}
	if out, isErr := call(admin, "delete_kept_file", policy); isErr || !strings.Contains(out, "Deleted policy.md") {
		t.Errorf("admin delete = %q (error %v)", out, isErr)
	}
	if out, isErr := call(member, "get_kept_file", policy); !isErr {
		t.Errorf("a deleted file is still readable: %q", out)
	}
}
