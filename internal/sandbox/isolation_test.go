package sandbox

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents"
)

// A runner belongs to one tenant, and only that tenant's sessions ever
// reach it.
func TestRunnerNeverReceivesAnotherTenantsSession(t *testing.T) {
	k := newKit(t, Options{})
	a, b := k.tenant(), k.tenant()
	ra := k.startRunner(a, NewRunner{Name: "shared-name"})
	ctx := context.Background()

	// Tenant B has no runner. A's being online and idle changes nothing.
	if _, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: b.TenantID}); !errors.Is(err, agents.ErrNoRunner) {
		t.Fatalf("tenant B opened a session with only tenant A's runner online: %v", err)
	}
	if entries, _ := os.ReadDir(ra.SessionDir("")); len(entries) != 0 {
		t.Fatalf("tenant A's runner received something: %v", entries)
	}

	// Now both have one, under the same name. Each lands on its own.
	rb := k.startRunner(b, NewRunner{Name: "shared-name"})
	for range 3 {
		sb, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: b.TenantID})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(rb.SessionDir(sb.ID())); err != nil {
			t.Fatalf("tenant B's session is not on tenant B's runner: %v", err)
		}
		if _, err := os.Stat(ra.SessionDir(sb.ID())); err == nil {
			t.Fatal("tenant B's session landed on tenant A's runner")
		}
		row, _ := getSession(ctx, k.pool, b.TenantID, uuid.MustParse(sb.ID()))
		if row == nil || row.RunnerID != rb.id {
			t.Fatalf("session row = %+v", row)
		}
		if err := sb.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// B's runner full: B is told it is busy, and never gets A's free slot.
	var held []agents.SandboxSession
	for {
		s, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: b.TenantID})
		if errors.Is(err, agents.ErrRunnersBusy) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, s)
		if len(held) > 10 {
			t.Fatal("tenant B opened more sessions than its runner has slots")
		}
	}
	if len(held) != defaultMaxSessions {
		t.Fatalf("tenant B held %d sessions, want its runner's %d", len(held), defaultMaxSessions)
	}
	if entries, _ := os.ReadDir(ra.SessionDir("")); len(entries) != 0 {
		t.Fatalf("overflow from tenant B reached tenant A's runner: %v", entries)
	}
	for _, s := range held {
		_ = s.Close(ctx)
	}
}

// Tenant isolation on the runners and sandbox_sessions tables: every
// read and write through another tenant's id finds nothing.
func TestTenantIsolationOnTables(t *testing.T) {
	k := newKit(t, Options{})
	a, b := k.tenant(), k.tenant()
	ctx := context.Background()
	_, ra := k.register(a, NewRunner{Name: "a-runner"})
	pendingA, err := k.svc.CreateRegistrationToken(ctx, a, NewRunner{Name: "a-pending"})
	if err != nil {
		t.Fatal(err)
	}
	sessA := SessionRow{ID: uuid.New(), TenantID: a.TenantID, RunnerID: ra, ExpiresAt: time.Now().Add(time.Hour)}
	if err := insertSession(ctx, k.pool, sessA, "owner-a", time.Minute); err != nil {
		t.Fatal(err)
	}

	// Reads.
	if list, err := k.svc.List(ctx, b); err != nil || len(list) != 0 {
		t.Fatalf("tenant B lists tenant A's runners: %+v, %v", list, err)
	}
	if r, err := getRunner(ctx, k.pool, b.TenantID, ra); err != nil || r != nil {
		t.Fatalf("getRunner across tenants = %+v, %v", r, err)
	}
	if s, err := getSession(ctx, k.pool, b.TenantID, sessA.ID); err != nil || s != nil {
		t.Fatalf("getSession across tenants = %+v, %v", s, err)
	}
	if on, err := k.svc.presence.Online(ctx, b.TenantID, []uuid.UUID{ra}); err != nil || on[ra] {
		t.Fatalf("presence across tenants = %v, %v", on, err)
	}

	// Writes: none of these, made as tenant B, may touch tenant A's rows.
	if _, err := k.svc.Revoke(ctx, b, ra.String()); !errors.Is(err, ErrNoSuchRunner) {
		t.Errorf("Revoke by id across tenants = %v", err)
	}
	if _, err := k.svc.Revoke(ctx, b, "a-runner"); !errors.Is(err, ErrNoSuchRunner) {
		t.Errorf("Revoke by name across tenants = %v", err)
	}
	if found, err := revokeRunner(ctx, k.pool, b.TenantID, ra); err != nil || found {
		t.Errorf("revokeRunner across tenants = %v, %v", found, err)
	}
	if n, err := k.svc.RevokeScope(ctx, b, ScopeAll); err != nil || n != 0 {
		t.Errorf("RevokeScope(all) as tenant B = %d, %v", n, err)
	}
	if err := endSession(ctx, k.pool, b.TenantID, sessA.ID, statusClosed); err != nil {
		t.Fatal(err)
	}
	if err := loseSessionsExcept(ctx, k.pool, b.TenantID, ra, nil); err != nil {
		t.Fatal(err)
	}
	// The owner lease and the pending request are tenant-scoped too.
	if ok, err := claimLease(ctx, k.pool, b.TenantID, sessA.ID, "owner-b", time.Minute); err != nil || ok {
		t.Errorf("claimLease across tenants = %v, %v", ok, err)
	}
	if ok, err := renewLease(ctx, k.pool, b.TenantID, sessA.ID, "owner-a", time.Minute); err != nil || ok {
		t.Errorf("renewLease across tenants = %v, %v", ok, err)
	}
	if ok, err := releaseLease(ctx, k.pool, b.TenantID, sessA.ID, "owner-a"); err != nil || ok {
		t.Errorf("releaseLease across tenants = %v, %v", ok, err)
	}
	if err := setPending(ctx, k.pool, b.TenantID, sessA.ID, "owner-a", "req", "hash"); !errors.Is(err, errNotOwner) {
		t.Errorf("setPending across tenants = %v", err)
	}
	if rows, err := openSessionsOn(ctx, k.pool, b.TenantID, ra); err != nil || len(rows) != 0 {
		t.Errorf("openSessionsOn across tenants = %v, %v", rows, err)
	}
	if revoked, err := touchRunner(ctx, k.pool, b.TenantID, ra); err != nil || !revoked {
		t.Errorf("touchRunner across tenants = %v, %v; an unknown runner must read as revoked", revoked, err)
	}
	if err := noteRunnerHello(ctx, k.pool, b.TenantID, ra, "evil-host", "v9"); err != nil {
		t.Fatal(err)
	}
	if err := Prune(ctx, k.pool, b.TenantID); err != nil {
		t.Fatal(err)
	}

	list, err := k.svc.List(ctx, a)
	if err != nil || len(list) != 2 {
		t.Fatalf("tenant A's runners after tenant B's attempts: %+v, %v", list, err)
	}
	for _, r := range list {
		if r.RevokedAt != nil || r.Hostname == "evil-host" {
			t.Errorf("tenant A's runner %s was changed by tenant B: %+v", r.Name, r.Runner)
		}
	}
	if s, _ := getSession(ctx, k.pool, a.TenantID, sessA.ID); s == nil || s.Status != statusOpen {
		t.Fatalf("tenant A's session was changed by tenant B: %+v", s)
	}
	if err := tryRegister(k, pendingA.Token); err != nil {
		t.Fatalf("tenant A's pending registration was cancelled by tenant B: %v", err)
	}

	// The same name in two tenants is two runners.
	if _, err := k.svc.CreateRegistrationToken(ctx, b, NewRunner{Name: "a-runner"}); err != nil {
		t.Fatalf("a runner name is not per-tenant: %v", err)
	}

	// Deleting a tenant takes its rows with it.
	if _, err := k.pool.Exec(ctx, `DELETE FROM tenants WHERE id = $1`, a.TenantID); err != nil {
		t.Fatal(err)
	}
	var runners, sessions int
	_ = k.pool.QueryRow(ctx, `SELECT count(*) FROM runners WHERE tenant_id = $1`, a.TenantID).Scan(&runners)
	_ = k.pool.QueryRow(ctx, `SELECT count(*) FROM sandbox_sessions WHERE tenant_id = $1`, a.TenantID).Scan(&sessions)
	if runners != 0 || sessions != 0 {
		t.Fatalf("rows outlive their tenant: %d runners, %d sessions", runners, sessions)
	}
}

func TestPrune(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	ctx := context.Background()
	_, fresh := k.register(c, NewRunner{Name: "fresh"})
	_, stale := k.register(c, NewRunner{Name: "stale"})
	if _, err := k.svc.CreateRegistrationToken(ctx, c, NewRunner{Name: "pending-new"}); err != nil {
		t.Fatal(err)
	}
	old, err := k.svc.CreateRegistrationToken(ctx, c, NewRunner{Name: "pending-old"})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := k.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE runners SET last_seen_at = now() - interval '31 days' WHERE tenant_id = $1 AND id = $2`, c.TenantID, stale)
	exec(`UPDATE runners SET last_seen_at = now() - interval '29 days' WHERE tenant_id = $1 AND id = $2`, c.TenantID, fresh)
	exec(`UPDATE runners SET created_at = now() - interval '2 days' WHERE tenant_id = $1 AND id = $2`, c.TenantID, old.Runner.ID)
	overdue := SessionRow{ID: uuid.New(), TenantID: c.TenantID, RunnerID: fresh, ExpiresAt: time.Now().Add(-time.Hour)}
	live := SessionRow{ID: uuid.New(), TenantID: c.TenantID, RunnerID: fresh, ExpiresAt: time.Now().Add(time.Hour)}
	for _, s := range []SessionRow{overdue, live} {
		if err := insertSession(ctx, k.pool, s, "owner", time.Minute); err != nil {
			t.Fatal(err)
		}
	}

	if err := Prune(ctx, k.pool, c.TenantID); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	list, _ := k.svc.List(ctx, c)
	names := map[string]bool{}
	for _, r := range list {
		names[r.Name] = true
	}
	if !names["fresh"] || !names["pending-new"] || names["stale"] || names["pending-old"] || len(list) != 2 {
		t.Fatalf("after prune: %v", names)
	}
	if s, _ := getSession(ctx, k.pool, c.TenantID, overdue.ID); s == nil || s.Status != "expired" {
		t.Fatalf("overdue session = %+v, want expired", s)
	}
	if s, _ := getSession(ctx, k.pool, c.TenantID, live.ID); s == nil || s.Status != statusOpen {
		t.Fatalf("live session = %+v, want open", s)
	}
}

func TestPresence(t *testing.T) {
	kinds := map[string]Presence{"memory": NewMemoryPresence()}
	if p := tryRedis(t); p != nil {
		kinds["redis"] = p
	}
	for name, p := range kinds {
		ctx := context.Background()
		tenant, other, id := uuid.New(), uuid.New(), uuid.New()
		if on, err := p.Online(ctx, tenant, []uuid.UUID{id}); err != nil || on[id] {
			t.Fatalf("%s: unknown runner online: %v, %v", name, on, err)
		}
		if err := p.Beat(ctx, tenant, id); err != nil {
			t.Fatal(err)
		}
		if on, _ := p.Online(ctx, tenant, []uuid.UUID{id, uuid.New()}); !on[id] || len(on) != 2 {
			t.Fatalf("%s: after a beat: %v", name, on)
		}
		if on, _ := p.Online(ctx, other, []uuid.UUID{id}); on[id] {
			t.Fatalf("%s: presence leaks across tenants", name)
		}
		if err := p.Drop(ctx, tenant, id); err != nil {
			t.Fatal(err)
		}
		if on, _ := p.Online(ctx, tenant, []uuid.UUID{id}); on[id] {
			t.Fatalf("%s: still online after drop", name)
		}
	}
	// The Redis key expires on its own: 45 s after the last heartbeat.
	if presenceTTL != 45*time.Second {
		t.Fatalf("presence TTL = %s, the protocol says 45 s", presenceTTL)
	}
}

// The presence key really is in Redis and really expires, so a Kit that
// dies without saying goodbye does not leave its runners "online".
func TestRedisPresenceExpires(t *testing.T) {
	p := testRedis(t).(*redisPresence)
	ctx := context.Background()
	tenant, id := uuid.New(), uuid.New()
	if err := p.Beat(ctx, tenant, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Drop(ctx, tenant, id) })
	ttl, err := p.rdb.TTL(ctx, presenceKey(tenant, id)).Result()
	if err != nil || ttl <= 30*time.Second || ttl > presenceTTL {
		t.Fatalf("presence key TTL = %s, %v; want about %s", ttl, err, presenceTTL)
	}
}

// With no Redis, production has no runners at all; the dev fallback keeps
// presence in memory.
func TestNoRedisNoRunners(t *testing.T) {
	k := newKitWithPresence(t, nil, Options{})
	c := k.tenant()
	reg, err := k.svc.CreateRegistrationToken(context.Background(), c, NewRunner{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tryRegister(k, reg.Token); err == nil {
		t.Fatal("a runner registered on a Kit with no Redis")
	}
	if _, err := k.svc.Sandbox().Open(context.Background(), agents.SandboxOpenRequest{TenantID: c.TenantID}); !errors.Is(err, agents.ErrNoRunner) {
		t.Fatalf("Open = %v, want ErrNoRunner", err)
	}
	if list, err := k.svc.List(context.Background(), c); err != nil || len(list) != 1 {
		t.Fatalf("List without Redis: %+v, %v", list, err)
	}

	dev := newKitWithPresence(t, NewMemoryPresence(), Options{})
	dc := dev.tenant()
	r := dev.startRunner(dc, NewRunner{})
	list, _ := dev.svc.List(context.Background(), dc)
	if len(list) != 1 || list[0].State != "online" || list[0].ID != r.id {
		t.Fatalf("dev runner with in-memory presence: %+v", list)
	}
}
