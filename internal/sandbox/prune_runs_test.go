package sandbox

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/filestore"
)

// A session still marked open for a run that is no longer running was
// left behind by a Kit process that died mid-run. Prune closes it; a
// session whose run is running, or that was opened a moment ago, stays.
func TestPrune_ClosesSessionsWhoseRunEnded(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	ctx := context.Background()
	_, runnerID := k.register(c, NewRunner{Name: "host"})

	run := func(status string) *uuid.UUID {
		id := uuid.New()
		if _, err := k.pool.Exec(ctx, `
			INSERT INTO agent_runs (id, tenant_id, agent_user_id, trigger, status)
			VALUES ($1, $2, $3, 'task', $4)`, id, c.TenantID, c.UserID, status); err != nil {
			t.Fatalf("inserting run: %v", err)
		}
		return &id
	}
	session := func(runID *uuid.UUID, age time.Duration) uuid.UUID {
		s := SessionRow{ID: uuid.New(), TenantID: c.TenantID, RunID: runID, RunnerID: runnerID, ExpiresAt: time.Now().Add(time.Hour)}
		if err := insertSession(ctx, k.pool, s, "owner", time.Minute); err != nil {
			t.Fatalf("inserting session: %v", err)
		}
		if _, err := k.pool.Exec(ctx,
			`UPDATE sandbox_sessions SET created_at = $3 WHERE tenant_id = $1 AND id = $2`,
			c.TenantID, s.ID, time.Now().Add(-age)); err != nil {
			t.Fatalf("ageing session: %v", err)
		}
		return s.ID
	}
	gone := uuid.New() // a run whose row no longer exists
	cases := []struct {
		name string
		id   uuid.UUID
		want string
	}{
		{"run failed", session(run("failed"), time.Hour), "closed"},
		{"run completed", session(run("completed"), time.Hour), "closed"},
		{"run parked on a card", session(run("waiting_decision"), time.Hour), "closed"},
		{"run row gone", session(&gone, time.Hour), "closed"},
		{"run still running", session(run("running"), time.Hour), statusOpen},
		{"run ended a moment ago", session(run("completed"), time.Second), statusOpen},
		{"no run at all", session(nil, time.Hour), statusOpen},
	}
	if err := Prune(ctx, k.pool, c.TenantID); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	for _, tc := range cases {
		s, err := getSession(ctx, k.pool, c.TenantID, tc.id)
		if err != nil || s == nil || s.Status != tc.want {
			t.Errorf("%s: session = %+v (%v), want %s", tc.name, s, err, tc.want)
		}
	}
}

// The same scheduled task prunes the tenant's kept files.
func TestPruneKeptFiles(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	ctx := context.Background()
	store := filestore.New(k.pool)
	sc := filestore.Scope{Kind: filestore.ScopeTenant, ID: c.TenantID}
	for _, v := range []string{"v1", "v2"} {
		if _, err := store.Write(ctx, filestore.WriteInput{TenantID: c.TenantID, Scope: sc, Path: "a.md", Data: []byte(v)}); err != nil {
			t.Fatalf("writing: %v", err)
		}
	}
	if _, err := k.pool.Exec(ctx, `
		UPDATE file_versions SET created_at = now() - interval '200 days', superseded_at = now() - interval '91 days'
		WHERE tenant_id = $1 AND sha256 = $2`, c.TenantID, filestore.Hash([]byte("v1"))); err != nil {
		t.Fatalf("ageing: %v", err)
	}
	if err := pruneKeptFiles(ctx, k.pool, c.TenantID); err != nil {
		t.Fatalf("pruneKeptFiles: %v", err)
	}
	f, err := store.Get(ctx, c.TenantID, sc, "a.md")
	if err != nil {
		t.Fatalf("loading: %v", err)
	}
	hist, err := store.History(ctx, c.TenantID, f.ID)
	if err != nil || len(hist) != 1 || hist[0].SHA256 != filestore.Hash([]byte("v2")) {
		t.Errorf("history after pruning = %+v, %v; want only the current version", hist, err)
	}
}
