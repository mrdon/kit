package services

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
)

// memWorld is one tenant with the cast the scoped-memory tests need: an
// admin, two ordinary people, and two named agents that share a role.
// Everything goes through RunMemoryTool, the single entry point both tool
// surfaces call, so what passes here holds for Slack/console chat and MCP
// alike.
type memWorld struct {
	t      *testing.T
	ctx    context.Context
	pool   *pgxpool.Pool
	svc    *MemoryService
	tenant *models.Tenant

	ada *Caller // admin
	don *Caller // in marketing
	eve *Caller // member only

	writer *Caller // agent in marketing, no subject
	triage *Caller // agent in marketing, no subject
}

const memRole = "marketing"

func newMemWorld(t *testing.T) *memWorld {
	t.Helper()
	pool := testdb.Open(t)
	ctx := context.Background()
	w := &memWorld{t: t, ctx: ctx, pool: pool, svc: &MemoryService{pool: pool}}
	w.tenant = w.newTenant()
	for _, r := range []string{models.RoleAdmin, models.RoleMember, memRole, "kitchen"} {
		if _, err := models.GetOrCreateRole(ctx, pool, w.tenant.ID, r, r); err != nil {
			t.Fatalf("creating role %s: %v", r, err)
		}
	}
	w.ada = w.person(w.tenant, "Ada Admin", models.RoleAdmin)
	w.don = w.person(w.tenant, "Don", memRole)
	w.eve = w.person(w.tenant, "Eve")
	w.writer = w.agent(w.tenant, "Copywriter", memRole)
	w.triage = w.agent(w.tenant, "Inbox Triage", memRole)
	return w
}

func (w *memWorld) newTenant() *models.Tenant {
	w.t.Helper()
	teamID := "T_mem_" + uuid.NewString()
	tenant, err := models.UpsertTenant(w.ctx, w.pool, teamID, "memory-test", "encrypted-placeholder",
		models.SanitizeSlug("mem-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		w.t.Fatalf("creating tenant: %v", err)
	}
	w.t.Cleanup(func() {
		// memories.source_session_id and friends don't cascade from the
		// tenant; memories go first.
		_, _ = w.pool.Exec(w.ctx, `DELETE FROM memories WHERE tenant_id = $1`, tenant.ID)
		_, _ = w.pool.Exec(w.ctx, `DELETE FROM tenants WHERE id = $1`, tenant.ID)
	})
	return tenant
}

func (w *memWorld) person(tenant *models.Tenant, name string, roles ...string) *Caller {
	w.t.Helper()
	u, err := models.GetOrCreateUser(w.ctx, w.pool, tenant.ID, "U"+strings.ToUpper(uuid.NewString()[:10]), name, "UTC")
	if err != nil {
		w.t.Fatalf("creating user %s: %v", name, err)
	}
	return w.callerFor(tenant, u.ID, roles...)
}

// agent creates a named agent the way the agents app stores one: a users
// row marked is_agent plus its profile.
func (w *memWorld) agent(tenant *models.Tenant, name string, roles ...string) *Caller {
	w.t.Helper()
	id := uuid.New()
	if _, err := w.pool.Exec(w.ctx, `
		INSERT INTO users (id, tenant_id, slack_user_id, display_name, timezone, is_agent)
		VALUES ($1, $2, $3, $4, 'UTC', true)`, id, tenant.ID, "agent:"+id.String(), name); err != nil {
		w.t.Fatalf("creating agent user %s: %v", name, err)
	}
	if _, err := w.pool.Exec(w.ctx,
		`INSERT INTO agent_profiles (tenant_id, user_id) VALUES ($1, $2)`, tenant.ID, id); err != nil {
		w.t.Fatalf("creating agent profile %s: %v", name, err)
	}
	return w.callerFor(tenant, id, roles...)
}

func (w *memWorld) callerFor(tenant *models.Tenant, userID uuid.UUID, roles ...string) *Caller {
	w.t.Helper()
	for _, r := range roles {
		if err := models.AssignRole(w.ctx, w.pool, tenant.ID, userID, r); err != nil {
			w.t.Fatalf("assigning %s: %v", r, err)
		}
	}
	u, err := models.GetUserByID(w.ctx, w.pool, tenant.ID, userID)
	if err != nil || u == nil {
		w.t.Fatalf("loading user: %v", err)
	}
	cr, err := NewRoleService(w.pool).ResolveCallerRoles(w.ctx, tenant, u.ID)
	if err != nil {
		w.t.Fatalf("resolving roles: %v", err)
	}
	return NewUserCaller(tenant, u, cr)
}

// about is the agent's caller in a run whose subject is that person.
func about(agent, subject *Caller) *Caller {
	c := *agent
	c.SubjectUserID = &subject.UserID
	return &c
}

// tool runs one memory tool as c and returns its text, or the refusal.
func (w *memWorld) tool(c *Caller, name string, args MemoryToolArgs) (string, error) {
	w.t.Helper()
	return w.svc.RunMemoryTool(w.ctx, c, name, args, uuid.Nil)
}

// save saves a memory as c and returns its id.
func (w *memWorld) save(c *Caller, args MemoryToolArgs) uuid.UUID {
	w.t.Helper()
	res, err := w.svc.SaveMemory(w.ctx, c, MemorySave{
		Content: args.Content, Scope: args.Scope, Agent: args.Agent, Kind: args.Kind, Name: args.Name,
		Description: args.Description, ExpiresAt: args.ExpiresAt, Key: args.Key,
	})
	if err != nil {
		w.t.Fatalf("saving %q in scope %q: %v", args.Content, args.Scope, err)
	}
	return res.ID
}

// canRead reports whether c reaches the memory holding marker through
// every read path: listing, search, get by id, and get by name.
func (w *memWorld) canRead(c *Caller, id uuid.UUID, name, marker string) (list, search, byID, byName bool) {
	w.t.Helper()
	out, _ := w.tool(c, "search_memories", MemoryToolArgs{})
	list = strings.Contains(out, marker)
	out, _ = w.tool(c, "search_memories", MemoryToolArgs{Query: marker})
	search = strings.Contains(out, marker)
	out, _ = w.tool(c, "get_memory", MemoryToolArgs{MemoryID: id.String()})
	byID = strings.Contains(out, marker)
	out, _ = w.tool(c, "get_memory", MemoryToolArgs{Name: name})
	byName = strings.Contains(out, marker)
	return
}

// wantRead fails unless every read path agrees with want.
func (w *memWorld) wantRead(who string, c *Caller, id uuid.UUID, name, marker string, want bool) {
	w.t.Helper()
	list, search, byID, byName := w.canRead(c, id, name, marker)
	if list != want || search != want || byID != want || byName != want {
		w.t.Errorf("%s reading %s: list=%v search=%v get-by-id=%v get-by-name=%v, want all %v",
			who, marker, list, search, byID, byName, want)
	}
}

// content returns a memory's body straight from the table, or "" if the
// row is gone.
func (w *memWorld) content(id uuid.UUID) string {
	w.t.Helper()
	var s string
	_ = w.pool.QueryRow(w.ctx, `SELECT content FROM memories WHERE id = $1`, id).Scan(&s)
	return s
}
