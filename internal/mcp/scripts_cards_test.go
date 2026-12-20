package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/apps/agents/sandboxfake"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
)

type noDM struct{}

func (noDM) OpenConversation(context.Context, string) (string, error) { return "D0TEST", nil }

var initCardApps sync.Once

// cardWorld is fileWorld with the real cards service behind the MCP
// gate, and resolving wired the way cmd/kit wires it: the approved tool
// runs as the approver through tools.Registry with the approval token.
type cardWorld struct {
	*fileWorld
	tenant *models.Tenant
	cards  *cards.CardService
}

func newCardWorld(t *testing.T) *cardWorld {
	t.Helper()
	fw := newFileWorld(t)
	initCardApps.Do(func() { apps.Init(fw.pool) })
	tenant, err := models.GetTenantByID(fw.ctx, fw.pool, fw.tenantID)
	if err != nil || tenant == nil {
		t.Fatalf("loading tenant: %v", err)
	}
	w := &cardWorld{fileWorld: fw, tenant: tenant, cards: cards.ServiceForGating()}
	for _, r := range []string{models.RoleAdmin, models.RoleMember} {
		if _, err := models.GetOrCreateRole(fw.ctx, fw.pool, fw.tenantID, r, r); err != nil {
			t.Fatalf("creating role %s: %v", r, err)
		}
	}
	w.admin, w.member = w.user(t, tenant, "Ada", models.RoleAdmin, models.RoleMember), w.user(t, tenant, "Mo", models.RoleMember)
	policies := tools.NewRegistry(fw.ctx, &services.Caller{TenantID: fw.tenantID, IsAdmin: true}, false).Policies()
	cards.ConfigurePolicyLookup(func(name string) tools.Policy { return policies[name] })
	cards.ConfigureToolExecutor(func(ctx context.Context, c *services.Caller, cardID, token uuid.UUID, name string, args json.RawMessage) (string, bool, error) {
		t, err := models.GetTenantByID(ctx, fw.pool, c.TenantID)
		if err != nil {
			return "", false, err
		}
		u, err := models.GetUserByID(ctx, fw.pool, c.TenantID, c.UserID)
		if err != nil || u == nil {
			return "", false, err
		}
		approved := approval.WithToken(ctx, approval.Mint(cardID, token))
		ec := &tools.ExecContext{Ctx: approved, Pool: fw.pool, Tenant: t, User: u, Svc: fw.svc}
		res, err := tools.NewRegistry(approved, c, false).ExecuteWithResult(ec, name, args)
		return res.Output, res.Halted, err
	})
	old := currentGateCreator
	SetGateCreator(w.cards)
	services.SetScriptSandbox(agents.ScriptSandbox(sandboxfake.New(t)))
	t.Cleanup(func() {
		SetGateCreator(old)
		services.SetScriptSandbox(nil)
	})
	return w
}

func (w *cardWorld) user(t *testing.T, tenant *models.Tenant, name string, roles ...string) *services.Caller {
	t.Helper()
	u, err := models.GetOrCreateUser(w.ctx, w.pool, tenant.ID, "U"+strings.ToUpper(uuid.NewString()[:10]), name, "UTC")
	if err != nil {
		t.Fatalf("creating user: %v", err)
	}
	for _, r := range roles {
		if err := models.AssignRole(w.ctx, w.pool, tenant.ID, u.ID, r); err != nil {
			t.Fatalf("assigning %s: %v", r, err)
		}
	}
	cr, err := services.NewRoleService(w.pool).ResolveCallerRoles(w.ctx, tenant, u.ID)
	if err != nil {
		t.Fatalf("resolving roles: %v", err)
	}
	return services.NewUserCaller(tenant, u, cr)
}

// mcpCall calls a script or job tool the way the MCP server routes it.
func (w *cardWorld) mcpCall(c *services.Caller, name string, args map[string]any) (string, bool) {
	w.t.Helper()
	var req mcp.CallToolRequest
	req.Params.Name = name
	req.Params.Arguments = args
	h := scriptMCPHandler(name, w.pool, w.svc)
	switch name {
	case services.ApproveScriptTool.Name:
		h = approveScriptMCP(w.svc)
	case "create_job", "update_job":
		h = withScriptJobs(jobMCPHandler)(name, w.pool, w.svc, nil)
	}
	res, err := h(auth.WithCaller(w.ctx, c), req)
	if err != nil {
		w.t.Fatalf("%s: %v", name, err)
	}
	return resultText(res), res.IsError
}

// halted calls a gated tool and returns the real card it filed.
func (w *cardWorld) halted(c *services.Caller, name string, args map[string]any) uuid.UUID {
	w.t.Helper()
	out, isErr := w.mcpCall(c, name, args)
	id, err := uuid.Parse(uuidRE.FindString(out))
	if isErr || !strings.HasPrefix(out, tools.HaltedPrefix) || err != nil {
		w.t.Fatalf("%s over MCP = %q (error %v), want HALTED and a card", name, out, isErr)
	}
	return id
}

func (w *cardWorld) resolve(c *services.Caller, card uuid.UUID) error {
	_, err := w.cards.ResolveDecision(w.ctx, c, card, "approve", noDM{})
	return err
}

func (w *cardWorld) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := w.pool.QueryRow(w.ctx, sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (w *cardWorld) status(t *testing.T, id string) string {
	t.Helper()
	var st string
	if err := w.pool.QueryRow(w.ctx, `SELECT status FROM scripts WHERE tenant_id = $1 AND id = $2`, w.tenantID, id).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// Over MCP, through the real cards service: approve_script files Kit's
// card, resolving it approves the script, and nobody who may not approve
// can, whichever way they come at it.
func TestScriptApprovalOverMCPThroughRealCards(t *testing.T) {
	w := newCardWorld(t)
	pending := `SELECT count(*) FROM app_cards WHERE tenant_id = $1 AND state = 'pending'`
	save := func(name, scope string) string {
		out, isErr := w.mcpCall(w.admin, "save_script", map[string]any{"name": name, "scope": scope, "description": "Says hello", "source": "print('hello from mcp')\n"})
		if isErr {
			t.Fatalf("save_script = %q", out)
		}
		return uuidRE.FindString(out)
	}
	id := save("hello", models.RoleMember)
	ask := map[string]any{"script_id": id, "version": 1}

	// Who cannot even ask: a member for the everyone role, an agent, and
	// an admin of another tenant.
	bot := *w.admin
	bot.AgentUser, bot.IsAdmin = true, false
	other := newCardWorld(t)
	for name, c := range map[string]*services.Caller{"a member": w.member, "an agent": &bot, "another tenant's admin": other.admin} {
		if out, isErr := w.mcpCall(c, "approve_script", ask); !isErr || strings.HasPrefix(out, tools.HaltedPrefix) {
			t.Errorf("%s asked for approval over MCP: %q", name, out)
		}
	}
	if out, isErr := w.mcpCall(w.member, "save_script", map[string]any{"name": "x", "scope": models.RoleMember, "description": "d", "source": "print(1)\n"}); !isErr {
		t.Errorf("a member saved to the everyone role over MCP: %q", out)
	}
	if n := w.count(t, pending, w.tenantID); n != 0 {
		t.Fatalf("%d cards were filed by people who may not ask", n)
	}

	card := w.halted(w.admin, "approve_script", ask)
	var body string
	if err := w.pool.QueryRow(w.ctx, `SELECT body FROM app_cards WHERE tenant_id = $1 AND id = $2 AND state = 'pending'`, w.tenantID, card).Scan(&body); err != nil {
		t.Fatalf("the card is not a real pending card: %v", err)
	}
	if !strings.Contains(body, `Requested by "Ada" (over MCP).`) || !strings.Contains(body, "hello from mcp") || w.status(t, id) != "draft" {
		t.Errorf("the card (script %s):\n%.400s", w.status(t, id), body)
	}
	// Who cannot answer it.
	for name, c := range map[string]*services.Caller{"a member": w.member, "an agent": &bot, "another tenant's admin": other.admin} {
		if err := w.resolve(c, card); err == nil || w.status(t, id) != "draft" {
			t.Fatalf("%s approved over a real card: %v", name, err)
		}
	}
	if err := w.resolve(w.admin, card); err != nil || w.status(t, id) != "approved" {
		t.Fatalf("an admin's approval through the real card: %v (script %s)", err, w.status(t, id))
	}
	if out, isErr := w.mcpCall(w.member, "run_script", map[string]any{"script_id": id}); isErr || !strings.Contains(out, "hello from mcp") {
		t.Errorf("the approved script over MCP = %q", out)
	}

	// Scheduling over MCP: a card for the caller alone, and nothing until
	// they confirm it.
	jobs := `SELECT count(*) FROM script_jobs WHERE tenant_id = $1`
	job := map[string]any{"description": "Nightly hello", "cron_expr": "0 3 * * *", "script_id": id, "output": map[string]any{"to": "card"}}
	card = w.halted(w.member, "create_job", job)
	if err := w.pool.QueryRow(w.ctx, `SELECT body FROM app_cards WHERE tenant_id = $1 AND id = $2`, w.tenantID, card).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `Requested by "Mo, user `) || !strings.Contains(body, "(over MCP)") || !strings.Contains(body, "approved version 1") || w.count(t, jobs, w.tenantID) != 0 {
		t.Errorf("the schedule card:\n%s", body)
	}
	for name, c := range map[string]*services.Caller{"an admin": w.admin, "another tenant's admin": other.admin} {
		if err := w.resolve(c, card); err == nil || w.count(t, jobs, w.tenantID) != 0 {
			t.Fatalf("%s confirmed someone else's schedule: %v", name, err)
		}
	}
	if err := w.resolve(w.member, card); err != nil || w.count(t, jobs, w.tenantID) != 1 {
		t.Fatalf("the owner's confirmation: %v (%d jobs)", err, w.count(t, jobs, w.tenantID))
	}
	if n := w.count(t, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND job_type = 'script' AND created_by = $2`, w.tenantID, w.member.UserID); n != 1 {
		t.Errorf("the job does not belong to the person who asked")
	}
}
