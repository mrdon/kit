package cards

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
)

// Migration 155 cancels pending cards for tools that now accept only a card
// the gate built, and leaves every other card alone. Running it again does
// nothing more.
func TestMigration_CancelsPendingCardsTheGateDidNotBuild(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	tenant, err := models.UpsertTenant(ctx, pool, "T_"+uuid.NewString()[:8], "unbuilt", "x", models.SanitizeSlug("unbuilt-"+uuid.NewString(), "T"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tenant.ID) })
	card := func(tool string, built bool) uuid.UUID {
		id := uuid.New()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO app_cards (id, tenant_id, kind, title, state) VALUES ($1, $2, 'decision', 't', 'pending')`, []any{id, tenant.ID}},
			{`INSERT INTO app_card_decisions (card_id, tenant_id, is_gate_artifact, built_by_gate) VALUES ($1, $2, true, $3)`, []any{id, tenant.ID, built}},
			{`INSERT INTO app_card_decision_options (card_id, tenant_id, option_id, sort_order, label, tool_name) VALUES ($1, $2, 'go', 0, 'Go', $3)`, []any{id, tenant.ID, tool}},
		} {
			if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	state := func(id uuid.UUID) string {
		var s string
		if err := pool.QueryRow(ctx, `SELECT state FROM app_cards WHERE tenant_id = $1 AND id = $2`, tenant.ID, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	deadSend, deadGrant := card("send_email", false), card("grant_delegation", false)
	liveSend, other := card("send_email", true), card("dm_user", false)

	raw, err := os.ReadFile("../../database/migrations/155_cancel_unbuilt_gate_cards.sql")
	if err != nil {
		t.Fatal(err)
	}
	up := strings.Split(strings.Split(string(raw), "-- +goose Up")[1], "-- +goose Down")[0]
	for range 2 {
		if _, err := pool.Exec(ctx, up); err != nil {
			t.Fatalf("running the migration: %v", err)
		}
	}
	for id, want := range map[uuid.UUID]string{deadSend: "cancelled", deadGrant: "cancelled", liveSend: "pending", other: "pending"} {
		if got := state(id); got != want {
			t.Errorf("card %s is %s, want %s", id, got, want)
		}
	}
}
