package scripts_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scripts"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools/approval"
)

type side struct {
	tenant uuid.UUID
	user   uuid.UUID
}

func newSide(t *testing.T, pool *pgxpool.Pool) side {
	t.Helper()
	ctx := context.Background()
	team := "T_scripts_" + uuid.NewString()
	tenant, err := models.UpsertTenant(ctx, pool, team, "scripts-test", "encrypted-placeholder",
		models.SanitizeSlug("scripts-"+uuid.NewString(), team), nil, nil)
	if err != nil {
		t.Fatalf("creating tenant: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenant.ID); err != nil {
			t.Logf("dropping tenant: %v", err)
		}
	})
	u, err := models.GetOrCreateUser(ctx, pool, tenant.ID, "U"+strings.ToUpper(uuid.NewString()[:10]), "Someone", "UTC")
	if err != nil {
		t.Fatalf("creating user: %v", err)
	}
	return side{tenant: tenant.ID, user: u.ID}
}

func draft(s side, source string) scripts.Draft {
	return scripts.Draft{TenantID: s.tenant, By: s.user, Source: source, Spec: scripts.Spec{
		Description: "test", InputSchema: json.RawMessage(`{"properties":{},"type":"object"}`), SampleArgs: json.RawMessage(`{}`),
	}}
}

// card makes a bare decision card to bind an approval to.
func card(t *testing.T, pool *pgxpool.Pool, s side) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(),
		`INSERT INTO app_cards (tenant_id, kind, title, body) VALUES ($1, 'decision', 't', 'b') RETURNING id`, s.tenant).Scan(&id)
	if err != nil {
		t.Fatalf("creating card: %v", err)
	}
	return id
}

func approve(t *testing.T, pool *pgxpool.Pool, st *scripts.Store, s side, sc *scripts.Script, v *scripts.Version) {
	t.Helper()
	ctx := context.Background()
	c := card(t, pool, s)
	if err := st.BindCard(ctx, s.tenant, sc.ID, v.ID, c, "hash", s.user, "test"); err != nil {
		t.Fatalf("binding card: %v", err)
	}
	if err := st.Approve(via(c), s.tenant, sc.ID, v.ID, v.SHA256, s.user); err != nil {
		t.Fatalf("approving: %v", err)
	}
}

// via is a context carrying the approval token of a resolved card, the
// way cards.ResolveDecision hands one to the tool it runs.
func via(cardID uuid.UUID) context.Context {
	return approval.WithToken(context.Background(), approval.Mint(cardID, uuid.New()))
}

func notFound(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, scripts.ErrNotFound) && !errors.Is(err, scripts.ErrStale) {
		t.Errorf("%s across tenants: got %v, want not found", what, err)
	}
}

// Every table is read and written by tenant: with another tenant's id,
// one tenant's script, versions, runs and job link do not exist.
func TestStore_TenantIsolationOnEveryTable(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	st := scripts.NewStore(pool)
	a, b := newSide(t, pool), newSide(t, pool)
	scope := scripts.Scope{Kind: scripts.ScopeTenant, ID: a.tenant}

	sc, v, err := st.Create(ctx, "report", scope, draft(a, "print('a')\n"))
	if err != nil {
		t.Fatal(err)
	}
	approve(t, pool, st, a, sc, v)
	runID, err := st.StartRun(ctx, scripts.RunStart{TenantID: a.tenant, ScriptID: &sc.ID, ScriptName: "report",
		VersionID: &v.ID, SHA256: v.SHA256, Trigger: scripts.TriggerPerson, RunBy: a.user, Args: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID := insertJob(t, pool, a)
	tx, _ := pool.Begin(ctx)
	if err := scripts.LinkJobTx(ctx, tx, a.tenant, scripts.Job{JobID: jobID, ScriptID: &sc.ID, Args: `{}`, Output: `{"to":"card"}`}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// scripts
	_, err = st.Get(ctx, b.tenant, sc.ID)
	notFound(t, "Get", err)
	_, err = st.Find(ctx, b.tenant, scope, "report")
	notFound(t, "Find", err)
	if list, _ := st.List(ctx, b.tenant, scripts.Filter{AllRoles: true, AllAgents: true}); len(list) != 0 {
		t.Errorf("tenant B lists %d scripts of tenant A", len(list))
	}
	// B's own tenant scope with A's scope id in the filter still finds nothing.
	if list, _ := st.List(ctx, b.tenant, scripts.Filter{RoleIDs: []uuid.UUID{a.tenant}, AgentIDs: []uuid.UUID{a.tenant}}); len(list) != 0 {
		t.Errorf("tenant B lists tenant A's scripts by scope id")
	}
	_, _, err = st.AddDraft(ctx, sc.ID, draft(b, "print('evil')\n"))
	notFound(t, "AddDraft", err)
	_, err = st.Retire(ctx, b.tenant, sc.ID, b.user)
	notFound(t, "Retire", err)

	// script_versions
	_, err = st.Version(ctx, b.tenant, sc.ID, v.ID)
	notFound(t, "Version", err)
	_, err = st.VersionNumber(ctx, b.tenant, sc.ID, 1)
	notFound(t, "VersionNumber", err)
	if briefs, _ := st.Briefs(ctx, b.tenant, []uuid.UUID{v.ID}); len(briefs) != 0 {
		t.Errorf("tenant B reads tenant A's version brief")
	}
	_, v2, err := st.AddDraft(ctx, sc.ID, draft(a, "print('a2')\n"))
	if err != nil {
		t.Fatal(err)
	}
	notFound(t, "BindCard", st.BindCard(ctx, b.tenant, sc.ID, v2.ID, card(t, pool, b), "h", b.user, "test"))
	notFound(t, "Approve", st.Approve(via(uuid.New()), b.tenant, sc.ID, v2.ID, v2.SHA256, b.user))

	// script_runs
	if runs, _ := st.Runs(ctx, b.tenant, &sc.ID, "", 10); len(runs) != 0 {
		t.Errorf("tenant B reads tenant A's runs")
	}
	if err := st.FinishRun(ctx, b.tenant, runID, scripts.RunEnd{OK: true, Summary: "forged"}); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.PruneRuns(ctx, b.tenant, time.Now().Add(1000*24*time.Hour)); n != 0 {
		t.Errorf("tenant B pruned %d of tenant A's runs", n)
	}
	runs, err := st.Runs(ctx, a.tenant, &sc.ID, "", 10)
	if err != nil || len(runs) != 1 || runs[0].Status != "running" || runs[0].Summary != "" {
		t.Fatalf("tenant A's run was changed from tenant B: %+v, %v", runs, err)
	}

	// script_jobs
	_, err = st.GetJob(ctx, b.tenant, jobID)
	notFound(t, "GetJob", err)
	notFound(t, "UpdateJob", st.UpdateJob(ctx, b.tenant, jobID, `{"x":1}`, ""))
	if _, _, err := st.RecordJobOutcome(ctx, b.tenant, jobID, true); err == nil {
		t.Errorf("tenant B counted a failure on tenant A's job")
	}
	if err := st.PauseJob(ctx, b.tenant, jobID, nil, "x"); err != nil {
		t.Fatal(err)
	}
	link, err := st.GetJob(ctx, a.tenant, jobID)
	if err != nil || link.Failures != 0 || link.Args != `{}` {
		t.Fatalf("tenant A's job link was changed from tenant B: %+v, %v", link, err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM jobs WHERE id = $1`, jobID).Scan(&status); err != nil || status != "active" {
		t.Fatalf("tenant A's job was paused from tenant B: %s, %v", status, err)
	}

	// And tenant A's script is as it was.
	got, err := st.Get(ctx, a.tenant, sc.ID)
	if err != nil || got.Status != scripts.StatusApproved || *got.ApprovedVersionID != v.ID {
		t.Fatalf("tenant A's script changed: %+v, %v", got, err)
	}
}

func insertJob(t *testing.T, pool *pgxpool.Pool, s side) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(), `
		INSERT INTO jobs (id, tenant_id, created_by, description, cron_expr, timezone, channel_id, run_once, next_run_at, job_type, lane, status)
		VALUES (gen_random_uuid(), $1, $2, 'script job', '0 9 * * *', 'UTC', '', false, now() + interval '1 day', 'script', 'function', 'active')
		RETURNING id`, s.tenant, s.user).Scan(&id)
	if err != nil {
		t.Fatalf("creating job: %v", err)
	}
	return id
}

// Approval at the store: only the script's current draft, bound to the
// approving card, with the hash it had when the card was made.
func TestStore_ApproveOnlyTheBoundCurrentDraft(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	st := scripts.NewStore(pool)
	a := newSide(t, pool)
	scope := scripts.Scope{Kind: scripts.ScopeTenant, ID: a.tenant}
	sc, v1, err := st.Create(ctx, "pin", scope, draft(a, "print(1)\n"))
	if err != nil {
		t.Fatal(err)
	}
	c1 := card(t, pool, a)
	if err := st.Approve(via(c1), a.tenant, sc.ID, v1.ID, v1.SHA256, a.user); !errors.Is(err, scripts.ErrWrongCard) {
		t.Fatalf("approved through a card that was never bound: %v", err)
	}
	if err := st.BindCard(ctx, a.tenant, sc.ID, v1.ID, c1, "h", a.user, "test"); err != nil {
		t.Fatal(err)
	}
	// With no resolved card on the context there is no approval at all,
	// whatever else the caller holds.
	if err := st.Approve(ctx, a.tenant, sc.ID, v1.ID, v1.SHA256, a.user); !errors.Is(err, scripts.ErrNoApproval) {
		t.Fatalf("approved with no approval token: %v", err)
	}
	if err := st.Approve(via(card(t, pool, a)), a.tenant, sc.ID, v1.ID, v1.SHA256, a.user); !errors.Is(err, scripts.ErrWrongCard) {
		t.Fatalf("approved through a different card: %v", err)
	}
	if err := st.Approve(via(c1), a.tenant, sc.ID, v1.ID, "0000", a.user); !errors.Is(err, scripts.ErrStale) {
		t.Fatalf("approved with the wrong content hash: %v", err)
	}
	// A newer draft replaces v1: its card approves nothing.
	_, v2, err := st.AddDraft(ctx, sc.ID, draft(a, "print(2)\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Approve(via(c1), a.tenant, sc.ID, v1.ID, v1.SHA256, a.user); !errors.Is(err, scripts.ErrStale) {
		t.Fatalf("approved a replaced draft: %v", err)
	}
	if got, _ := st.Get(ctx, a.tenant, sc.ID); got.Status != scripts.StatusDraft || got.ApprovedVersionID != nil {
		t.Fatalf("script became runnable: %+v", got)
	}
	approve(t, pool, st, a, sc, v2)
	got, _ := st.Get(ctx, a.tenant, sc.ID)
	if got.Status != scripts.StatusApproved || *got.ApprovedVersionID != v2.ID || got.ApprovedSHA256 != v2.SHA256 || got.DraftVersionID != nil {
		t.Fatalf("after approval: %+v", got)
	}
	// Editing after approval: a new draft, and the approved pin stays put.
	_, v3, err := st.AddDraft(ctx, sc.ID, draft(a, "print(3)\n"))
	if err != nil {
		t.Fatal(err)
	}
	got, _ = st.Get(ctx, a.tenant, sc.ID)
	if *got.ApprovedVersionID != v2.ID || got.ApprovedSHA256 != v2.SHA256 || *got.DraftVersionID != v3.ID || v3.Number != 3 {
		t.Fatalf("a new draft moved the approved pin: %+v (v3 number %d)", got, v3.Number)
	}
	if _, err := st.Version(ctx, a.tenant, sc.ID, v2.ID); err != nil {
		t.Fatalf("the approved version was deleted by a later draft: %v", err)
	}
}

func TestStore_ConcurrentRunCapAndPrune(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	st := scripts.NewStore(pool)
	a, b := newSide(t, pool), newSide(t, pool)
	start := func(s side) (uuid.UUID, error) {
		return st.StartRun(ctx, scripts.RunStart{TenantID: s.tenant, Builtin: "csv-summary", ScriptName: "csv-summary",
			Trigger: scripts.TriggerPerson, RunBy: s.user})
	}
	var ids []uuid.UUID
	for range scripts.MaxConcurrentRuns {
		id, err := start(a)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if _, err := start(a); !errors.Is(err, scripts.ErrTooManyRuns) {
		t.Fatalf("run past the cap: %v", err)
	}
	if _, err := start(b); err != nil {
		t.Fatalf("one tenant's cap blocked another: %v", err)
	}
	if err := st.FinishRun(ctx, a.tenant, ids[0], scripts.RunEnd{OK: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := start(a); err != nil {
		t.Fatalf("a finished run did not free a slot: %v", err)
	}

	// Prune: old finished runs go, recent ones stay, and a run left
	// "running" by a dead process is closed as failed.
	if _, err := pool.Exec(ctx, `UPDATE script_runs SET started_at = now() - interval '100 days' WHERE tenant_id = $1 AND id = $2`, a.tenant, ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE script_runs SET started_at = now() - interval '2 days' WHERE tenant_id = $1 AND id = $2`, a.tenant, ids[1]); err != nil {
		t.Fatal(err)
	}
	n, err := st.PruneRuns(ctx, a.tenant, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("pruned %d runs (%v), want 1", n, err)
	}
	var status, errText string
	if err := pool.QueryRow(ctx, `SELECT status, error FROM script_runs WHERE tenant_id = $1 AND id = $2`, a.tenant, ids[1]).Scan(&status, &errText); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || !strings.Contains(errText, "abandoned") {
		t.Fatalf("stale running run: status %s, error %q", status, errText)
	}
}

// A card Kit filed and could not bind is withdrawn: it stops being
// pending, in its own tenant only.
func TestStore_WithdrawCard(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	st := scripts.NewStore(pool)
	a, b := newSide(t, pool), newSide(t, pool)
	c := card(t, pool, a)
	state := func() (s string) {
		if err := pool.QueryRow(ctx, `SELECT state FROM app_cards WHERE tenant_id = $1 AND id = $2`, a.tenant, c).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if err := st.WithdrawCard(ctx, b.tenant, c); err != nil || state() != "pending" {
		t.Fatalf("another tenant withdrew the card: %v, state %s", err, state())
	}
	if err := st.WithdrawCard(ctx, a.tenant, c); err != nil || state() != "cancelled" {
		t.Fatalf("withdrawing: %v, state %s", err, state())
	}
}
