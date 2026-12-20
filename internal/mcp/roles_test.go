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

// A role tool called with the role's argument misspelled ("role" for
// "role_name") says which argument is missing. It used to answer
// `"": role does not exist`, which reads as a typo in the role's name.
func TestRoleMCP_MissingRoleArgumentIsNamed(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	svc := services.New(pool, nil, "", nil)

	teamID := "T_rolemcp_" + uuid.NewString()
	tenant, err := models.UpsertTenant(ctx, pool, teamID, "role-mcp", "encrypted-placeholder",
		models.SanitizeSlug("rolemcp-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		t.Fatalf("creating tenant: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM tenants WHERE id = $1`, tenant.ID) })
	for _, r := range []string{models.RoleAdmin, models.RoleMember, "marketing"} {
		if _, err := models.GetOrCreateRole(ctx, pool, tenant.ID, r, r); err != nil {
			t.Fatalf("creating role: %v", err)
		}
	}
	u, err := models.GetOrCreateUser(ctx, pool, tenant.ID, "U"+strings.ToUpper(uuid.NewString()[:10]), "Ada", "UTC")
	if err != nil {
		t.Fatalf("creating user: %v", err)
	}
	if err := models.AssignRole(ctx, pool, tenant.ID, u.ID, models.RoleAdmin); err != nil {
		t.Fatalf("making an admin: %v", err)
	}
	cr, err := services.NewRoleService(pool).ResolveCallerRoles(ctx, tenant, u.ID)
	if err != nil {
		t.Fatalf("resolving roles: %v", err)
	}
	admin := services.NewUserCaller(tenant, u, cr)

	call := func(name string, args map[string]any) (string, error) {
		var req mcp.CallToolRequest
		req.Params.Name = name
		req.Params.Arguments = args
		res, err := roleMCPHandler(name, pool, svc)(auth.WithCaller(ctx, admin), req)
		if err != nil {
			return "", err
		}
		var text strings.Builder
		for _, part := range res.Content {
			if tc, ok := part.(mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		return text.String(), nil
	}

	for tool, tc := range map[string]struct {
		args map[string]any
		want string
	}{
		"assign_role":       {map[string]any{"role": "marketing", "slack_user_id": u.SlackUserID}, "role_name is required"},
		"unassign_role":     {map[string]any{"name": "marketing", "slack_user_id": u.SlackUserID}, "role_name is required"},
		"list_role_members": {map[string]any{"role": "marketing"}, "role_name is required"},
		"create_role":       {map[string]any{"role_name": "bartender"}, "name is required"},
		"update_role":       {map[string]any{"role_name": "marketing", "description": "x"}, "name is required"},
		"delete_role":       {map[string]any{"role_name": "marketing"}, "name is required"},
	} {
		out, err := call(tool, tc.args)
		if err == nil {
			t.Errorf("%s with the argument misnamed should be refused, got %q", tool, out)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), `""`) {
			t.Errorf("%s: error = %q, want it to say %q", tool, err, tc.want)
		}
	}
	var blank int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM roles WHERE tenant_id = $1 AND btrim(name) = ''`, tenant.ID).Scan(&blank); err != nil || blank != 0 {
		t.Errorf("roles with a blank name = %d (err %v), want none", blank, err)
	}

	// Spelled right, it still works.
	out, err := call("assign_role", map[string]any{"role_name": "marketing", "slack_user_id": u.SlackUserID})
	if err != nil || !strings.Contains(out, "Role 'marketing' assigned") {
		t.Errorf("assign_role = %q, %v", out, err)
	}
}
