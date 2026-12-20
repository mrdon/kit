package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools"
)

// A job whose cron stops parsing is parked: taken out of the schedule
// with the reason on it. Giving it a schedule that does parse, with
// update_job on either surface, is the way back.
func TestUpdateJob_ANewScheduleReactivatesAParkedJob(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	svc := services.New(pool, nil, "", nil)

	teamID := "T_jobmcp_" + uuid.NewString()
	tenant, err := models.UpsertTenant(ctx, pool, teamID, "job-mcp", "encrypted-placeholder",
		models.SanitizeSlug("jobmcp-"+uuid.NewString(), teamID), nil, nil)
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

	viaMCP := func(args map[string]any) (string, bool) {
		t.Helper()
		var req mcp.CallToolRequest
		req.Params.Name = "update_job"
		req.Params.Arguments = args
		res, err := jobMCPHandler("update_job", pool, svc, nil)(auth.WithCaller(ctx, admin), req)
		if err != nil {
			t.Fatalf("mcp update_job: protocol error %v", err)
		}
		var text strings.Builder
		for _, part := range res.Content {
			if tc, ok := part.(mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		return text.String(), res.IsError
	}
	viaLoop := func(args map[string]any) (string, bool) {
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
		// The loop has no error flag: a refusal is the text it returns.
		return out, out != "Job updated."
	}

	job, err := models.CreateJob(ctx, pool, tenant.ID, user.ID, "Morning summary", "0 9 * * *", "UTC", "C1", "", nil, false, nil, nil, &user.ID)
	if err != nil {
		t.Fatalf("creating job: %v", err)
	}
	// park does what the scheduler does to a claimed job it cannot give
	// a next run.
	park := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE jobs SET status = 'active', next_run_at = now() - interval '1 minute' WHERE tenant_id = $1 AND id = $2`,
			tenant.ID, job.ID); err != nil {
			t.Fatal(err)
		}
		claimed, err := models.ClaimDueTasksForTenants(ctx, pool, []uuid.UUID{tenant.ID}, models.JobLaneAgent, 1, 0)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim: %d, %v", len(claimed), err)
		}
		if rel, err := models.ParkJob(ctx, pool, tenant.ID, job.ID, claimed[0].ClaimToken, "cannot schedule the next run: bad cron"); err != nil || !rel.Applied {
			t.Fatalf("parking: %+v, %v", rel, err)
		}
		if j, _ := models.GetJob(ctx, pool, tenant.ID, job.ID); j == nil || j.Status != models.JobStatusInactive || j.LastError == nil {
			t.Fatalf("the job should be parked with its reason: %+v", j)
		}
	}

	surfaces := map[string]func(map[string]any) (string, bool){"mcp": viaMCP, "loop": viaLoop}
	crons := map[string]string{"mcp": "30 7 * * 1-5", "loop": "15 18 * * *"}
	for name, update := range surfaces {
		park()
		// Nothing short of a schedule brings it back.
		if out, refused := update(map[string]any{"id": job.ID.String(), "description": "Morning summary, renamed"}); refused {
			t.Fatalf("%s: changing the description: %s", name, out)
		}
		if j, _ := models.GetJob(ctx, pool, tenant.ID, job.ID); j.Status != models.JobStatusInactive {
			t.Errorf("%s: a description change reactivated the job (status %q)", name, j.Status)
		}
		if out, refused := update(map[string]any{"id": job.ID.String(), "cron_expr": "every now and then"}); !refused || !strings.Contains(out, "Invalid cron expression") {
			t.Errorf("%s: a cron that does not parse: %q (refused=%v), want refused", name, out, refused)
		}
		if j, _ := models.GetJob(ctx, pool, tenant.ID, job.ID); j.Status != models.JobStatusInactive {
			t.Errorf("%s: a refused schedule reactivated the job (status %q)", name, j.Status)
		}

		if out, refused := update(map[string]any{"id": job.ID.String(), "cron_expr": crons[name]}); refused || out != "Job updated." {
			t.Fatalf("%s: a new schedule: %q (refused=%v)", name, out, refused)
		}
		j, err := models.GetJob(ctx, pool, tenant.ID, job.ID)
		if err != nil || j == nil {
			t.Fatalf("%s: reloading: %v", name, err)
		}
		if j.Status != models.JobStatusActive || j.LastError != nil || j.CronExpr != crons[name] || !j.NextRunAt.After(time.Now()) {
			t.Errorf("%s: after a new schedule: status %q last_error %v cron %q next %v; want active, cleared, on the new cron, due in the future",
				name, j.Status, j.LastError, j.CronExpr, j.NextRunAt)
		}
	}

	// Both surfaces refuse the same things in the same words.
	once := time.Now().Add(time.Hour)
	oneTime, err := models.CreateJob(ctx, pool, tenant.ID, user.ID, "Just once", "", "UTC", "C1", "", nil, true, &once, nil, &user.ID)
	if err != nil {
		t.Fatalf("creating one-time job: %v", err)
	}
	mcpOut, mcpRefused := viaMCP(map[string]any{"id": oneTime.ID.String(), "cron_expr": "0 9 * * *"})
	loopOut, loopRefused := viaLoop(map[string]any{"id": oneTime.ID.String(), "cron_expr": "0 9 * * *"})
	if !mcpRefused || !loopRefused || mcpOut != loopOut || !strings.Contains(mcpOut, "one-time job") {
		t.Errorf("rescheduling a one-time job: mcp %q (%v), loop %q (%v); want both refused alike", mcpOut, mcpRefused, loopOut, loopRefused)
	}
	mcpOut, _ = viaMCP(map[string]any{"id": job.ID.String()})
	loopOut, _ = viaLoop(map[string]any{"id": job.ID.String()})
	if mcpOut != services.JobUpdateNothing || loopOut != services.JobUpdateNothing {
		t.Errorf("an update that names nothing: mcp %q, loop %q", mcpOut, loopOut)
	}
}
