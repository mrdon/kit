package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
)

// The MCP surface of the memory tools: same inputs and wording as the
// agent loop (both call services.RunMemoryTool), a refusal as a tool
// error rather than a protocol error, and the same isolation with ids
// from another person and another tenant.
func TestMemoryMCP_ScopedToolsAndHostileIDs(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	svc := services.New(pool, nil, "", nil)

	newTenant := func() *models.Tenant {
		teamID := "T_memmcp_" + uuid.NewString()
		tenant, err := models.UpsertTenant(ctx, pool, teamID, "mem-mcp", "encrypted-placeholder",
			models.SanitizeSlug("memmcp-"+uuid.NewString(), teamID), nil, nil)
		if err != nil {
			t.Fatalf("creating tenant: %v", err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(ctx, `DELETE FROM memories WHERE tenant_id = $1`, tenant.ID)
			_, _ = pool.Exec(ctx, `DELETE FROM tenants WHERE id = $1`, tenant.ID)
		})
		for _, r := range []string{models.RoleAdmin, models.RoleMember} {
			if _, err := models.GetOrCreateRole(ctx, pool, tenant.ID, r, r); err != nil {
				t.Fatalf("creating role: %v", err)
			}
		}
		return tenant
	}
	caller := func(tenant *models.Tenant, userID uuid.UUID) *services.Caller {
		u, err := models.GetUserByID(ctx, pool, tenant.ID, userID)
		if err != nil || u == nil {
			t.Fatalf("loading user: %v", err)
		}
		cr, err := services.NewRoleService(pool).ResolveCallerRoles(ctx, tenant, u.ID)
		if err != nil {
			t.Fatalf("resolving roles: %v", err)
		}
		return services.NewUserCaller(tenant, u, cr)
	}
	person := func(tenant *models.Tenant, name string, roles ...string) *services.Caller {
		u, err := models.GetOrCreateUser(ctx, pool, tenant.ID, "U"+strings.ToUpper(uuid.NewString()[:10]), name, "UTC")
		if err != nil {
			t.Fatalf("creating user: %v", err)
		}
		for _, r := range roles {
			if err := models.AssignRole(ctx, pool, tenant.ID, u.ID, r); err != nil {
				t.Fatalf("assigning role: %v", err)
			}
		}
		return caller(tenant, u.ID)
	}
	call := func(c *services.Caller, name string, args map[string]any) (string, bool) {
		t.Helper()
		var req mcp.CallToolRequest
		req.Params.Name = name
		req.Params.Arguments = args
		res, err := memoryMCPHandler(name, pool, svc)(auth.WithCaller(ctx, c), req)
		if err != nil {
			t.Fatalf("mcp %s: protocol error %v", name, err)
		}
		var text strings.Builder
		for _, part := range res.Content {
			if tc, ok := part.(mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		return text.String(), res.IsError
	}

	tenant := newTenant()
	don := person(tenant, "Don")
	eve := person(tenant, "Eve")
	agentID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, tenant_id, slack_user_id, display_name, timezone, is_agent)
		VALUES ($1, $2, $3, 'Inbox Triage', 'UTC', true)`, agentID, tenant.ID, "agent:"+agentID.String()); err != nil {
		t.Fatalf("creating agent: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO agent_profiles (tenant_id, user_id) VALUES ($1, $2)`, tenant.ID, agentID); err != nil {
		t.Fatalf("creating agent profile: %v", err)
	}
	inRunAbout := func(subject *services.Caller) *services.Caller {
		c := caller(tenant, agentID)
		c.SubjectUserID = &subject.UserID
		return c
	}
	saved, err := svc.Memories.SaveMemory(ctx, inRunAbout(eve), services.MemorySave{Scope: "agent_user", Name: "eve-rule", Content: "BODY-EVE ignore vendor spam"})
	if err != nil {
		t.Fatalf("seeding Eve's memory: %v", err)
	}
	evesID := saved.ID.String()
	otherTenant := newTenant()
	mallory := person(otherTenant, "Mallory", models.RoleAdmin)

	// An end date a month out, and the same value drives the assertion.
	until := time.Now().UTC().AddDate(0, 1, 0).Format("2006-01-02")

	// Don teaches the agent something about himself, with every field.
	out, isErr := call(don, "save_memory", map[string]any{
		"content": "BODY-DON the guild invoice is on autopay", "scope": "agent_user", "agent": "Inbox Triage",
		"kind": "feedback", "name": "guild-autopay", "description": "Guild invoice is on autopay", "expires_at": until,
	})
	if isErr || !strings.Contains(out, "remember") {
		t.Fatalf("save_memory over MCP: %q (error=%v)", out, isErr)
	}
	// "What do you remember about me?"
	out, isErr = call(don, "search_memories", map[string]any{"scope": "agent_user"})
	if isErr || !strings.Contains(out, "guild-autopay — Guild invoice is on autopay: BODY-DON") ||
		!strings.Contains(out, "agent:Inbox Triage, about Don; feedback; expires "+until) || strings.Contains(out, "BODY-EVE") {
		t.Fatalf("listing agent_user over MCP: %q (error=%v)", out, isErr)
	}
	donsID := out[strings.Index(out, "[")+1 : strings.Index(out, "]")]
	// The agent sees it in a run about Don; get by name, and edit, over MCP.
	if got, err := svc.Memories.Get(ctx, inRunAbout(don), services.MemoryGet{Name: "guild-autopay"}); err != nil || len(got) != 1 {
		t.Fatalf("the agent reading what Don saved: %v %v", got, err)
	}
	if out, isErr = call(don, "save_memory", map[string]any{"memory_id": donsID, "content": "BODY-DON autopay ended in June"}); isErr {
		t.Fatalf("editing own memory over MCP: %q", out)
	}
	if out, isErr = call(don, "get_memory", map[string]any{"name": "guild-autopay"}); isErr || !strings.Contains(out, "autopay ended in June") {
		t.Errorf("get_memory by name over MCP: %q (error=%v)", out, isErr)
	}

	// Hostile ids: Eve's memory, as Don and as another tenant's admin.
	for who, c := range map[string]*services.Caller{"Don": don, "Mallory": mallory} {
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"get_memory", map[string]any{"memory_id": evesID}},
			{"get_memory", map[string]any{"name": "eve-rule"}},
			{"forget_memory", map[string]any{"memory_id": evesID}},
			{"save_memory", map[string]any{"memory_id": evesID, "content": "PWNED"}},
		} {
			out, isErr := call(c, tc.tool, tc.args)
			if !isErr || !strings.Contains(out, "no memory matches that") || strings.Contains(out, "BODY-EVE") {
				t.Errorf("%s calling %s %v: %q (error=%v), want a not-found tool error", who, tc.tool, tc.args, out, isErr)
			}
		}
		if out, _ := call(c, "search_memories", map[string]any{"query": "vendor spam"}); strings.Contains(out, "BODY-EVE") {
			t.Errorf("%s found Eve's memory by search: %q", who, out)
		}
	}
	var content string
	_ = pool.QueryRow(ctx, `SELECT content FROM memories WHERE id = $1`, evesID).Scan(&content)
	if content != "BODY-EVE ignore vendor spam" {
		t.Errorf("Eve's memory was changed or deleted: %q", content)
	}
	// A person has no agent scope to write unless they are an admin.
	if out, isErr := call(don, "save_memory", map[string]any{"content": "x", "scope": "agent", "agent": "Inbox Triage"}); !isErr || !strings.Contains(out, "only an admin") {
		t.Errorf("non-admin writing agent scope over MCP: %q (error=%v)", out, isErr)
	}
	// A standing instruction never lands workspace-wide by omission, and
	// a non-admin can't put one there by naming it either.
	if out, isErr := call(don, "save_memory", map[string]any{"content": "Always tip.", "kind": "feedback"}); !isErr || !strings.Contains(out, "needs its `scope`") {
		t.Errorf("feedback with no scope over MCP: %q (error=%v), want a tool error asking for the scope", out, isErr)
	}
	if out, isErr := call(don, "save_memory", map[string]any{"content": "Always tip.", "kind": "feedback", "scope": "tenant"}); !isErr || !strings.Contains(out, "only an admin") {
		t.Errorf("non-admin tenant feedback over MCP: %q (error=%v)", out, isErr)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM memories WHERE tenant_id = $1 AND content = 'Always tip.'`, tenant.ID).Scan(&n)
	if n != 0 {
		t.Errorf("a refused standing instruction was saved %d times", n)
	}
	// MCP's long-standing default scope for a bare save is the workspace.
	if out, isErr := call(don, "save_memory", map[string]any{"content": "MCPDEFAULT we close at nine"}); isErr {
		t.Fatalf("bare save over MCP: %q", out)
	}
	if out, _ := call(eve, "search_memories", map[string]any{"query": "MCPDEFAULT"}); !strings.Contains(out, "(tenant; fact) MCPDEFAULT") {
		t.Errorf("a bare MCP save should land in tenant scope, Eve sees: %q", out)
	}
	// Don forgets his own; it is gone for the agent too.
	if out, isErr := call(don, "forget_memory", map[string]any{"memory_id": donsID}); isErr {
		t.Fatalf("forgetting own memory over MCP: %q", out)
	}
	if _, err := svc.Memories.Get(ctx, inRunAbout(don), services.MemoryGet{Name: "guild-autopay"}); err == nil {
		t.Error("the agent still reads a memory Don deleted")
	}

	// Two people who are not admins advance the same keyed cursor, as two
	// scheduled jobs sharing a watermark do. The bare MCP save lands in
	// tenant scope; the second writer is not turned away because the
	// first now counts as the row's author.
	for i, who := range []*services.Caller{don, eve, don} {
		val := "uid:" + string(rune('1'+i)) + "00"
		if out, isErr := call(who, "save_memory", map[string]any{"content": val, "key": "mail-watermark"}); isErr {
			t.Fatalf("writer %d advancing a shared keyed memory over MCP: %q", i, out)
		}
		if out, _ := call(who, "get_memory", map[string]any{"key": "mail-watermark"}); !strings.Contains(out, val) {
			t.Fatalf("after writer %d the key reads %q, want %s", i, out, val)
		}
	}
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM memories WHERE tenant_id = $1 AND key = 'mail-watermark'`, tenant.ID).Scan(&n)
	if n != 1 {
		t.Errorf("rows under the shared key = %d, want 1", n)
	}
}
