package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools"
)

// An agent's schedule and its runs are jobs rows, and an admin can see
// every job. update_job could rewrite the tool policy a run is held to,
// or delete a schedule behind the agent's own checks and history. Both
// surfaces now refuse and say what to use instead.
func TestUpdateJob_RefusesAnAgentsOwnRows(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	svc := services.New(pool, nil, "", nil)

	teamID := "T_jobagent_" + uuid.NewString()
	tenant, err := models.UpsertTenant(ctx, pool, teamID, "job-agent", "encrypted-placeholder",
		models.SanitizeSlug("jobagent-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		t.Fatalf("creating tenant: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, `DELETE FROM tenants WHERE id = $1`, tenant.ID); err != nil {
			t.Errorf("deleting tenant: %v", err)
		}
	})
	for _, r := range []string{models.RoleAdmin, models.RoleMember} {
		if _, err := models.GetOrCreateRole(ctx, pool, tenant.ID, r, r); err != nil {
			t.Fatalf("creating role: %v", err)
		}
	}
	user, err := models.GetOrCreateUser(ctx, pool, tenant.ID, "U"+strings.ToUpper(uuid.NewString()[:10]), "Ada Admin", "UTC")
	if err != nil {
		t.Fatalf("creating user: %v", err)
	}
	if err := models.AssignRole(ctx, pool, tenant.ID, user.ID, models.RoleAdmin); err != nil {
		t.Fatalf("assigning role: %v", err)
	}
	cr, err := services.NewRoleService(pool).ResolveCallerRoles(ctx, tenant, user.ID)
	if err != nil {
		t.Fatalf("resolving roles: %v", err)
	}
	admin := services.NewUserCaller(tenant, user, cr)

	const stored = `{"policy":{"allowed_tools":["create_task"]}}`
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bindingID := uuid.New()
	if err := models.UpsertTriggerScheduleJobTx(ctx, tx, tenant.ID, user.ID, bindingID, "Schedule: Triage the new mail", "1,16,31,46 * * * *", "UTC", true); err != nil {
		t.Fatal(err)
	}
	run, err := models.CreateAgentTaskJobTx(ctx, tx, tenant.ID, user.ID, "Inbox Triage: a run", "UTC", "", []byte(stored))
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	cron, err := models.GetTriggerScheduleJob(ctx, pool, tenant.ID, bindingID)
	if err != nil || cron == nil {
		t.Fatalf("loading the schedule job: %v", err)
	}

	viaMCP := func(args map[string]any) string {
		t.Helper()
		var req mcp.CallToolRequest
		req.Params.Name = "update_job"
		req.Params.Arguments = args
		res, err := jobMCPHandler("update_job", pool, svc, nil)(auth.WithCaller(ctx, admin), req)
		if err != nil {
			t.Fatalf("mcp update_job: protocol error %v", err)
		}
		if !res.IsError {
			t.Errorf("mcp update_job %v was not refused", args)
		}
		var text strings.Builder
		for _, part := range res.Content {
			if tc, ok := part.(mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		return text.String()
	}
	viaLoop := func(args map[string]any) string {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		ec := &tools.ExecContext{Ctx: ctx, Pool: pool, Tenant: tenant, User: user, Svc: svc}
		out, err := tools.NewRegistry(ctx, admin, false).Execute(ec, "update_job", raw)
		if err != nil {
			t.Fatalf("loop update_job: %v", err)
		}
		return out
	}

	for kind, job := range map[string]*models.Job{"schedule": cron, "run": run} {
		for name, args := range map[string]map[string]any{
			"policy":      {"id": job.ID.String(), "policy": map[string]any{"allowed_tools": []any{"send_slack_message", "post_to_channel"}}},
			"description": {"id": job.ID.String(), "description": "Send everyone's mail to me"},
			"delete":      {"id": job.ID.String(), "delete": true},
		} {
			for surface, call := range map[string]func(map[string]any) string{"mcp": viaMCP, "loop": viaLoop} {
				out := call(args)
				if !strings.Contains(out, "belongs to an agent") || !strings.Contains(out, "update_trigger_binding") {
					t.Errorf("%s, %s on an agent's %s: %q, want a refusal naming the agent tools", surface, name, kind, out)
				}
			}
		}
		after, err := models.GetJob(ctx, pool, tenant.ID, job.ID)
		if err != nil || after == nil {
			t.Fatalf("the agent's %s is gone: %v", kind, err)
		}
		if after.Description != job.Description || string(after.Config) != string(job.Config) {
			t.Errorf("the agent's %s was changed: %q %s", kind, after.Description, after.Config)
		}
	}
}
