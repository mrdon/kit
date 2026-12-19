package agents

// Agents are users, so they turn up wherever users do. These tests pin
// the places that are for people only.

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

func TestAgentsStayOutOfHumanOnlyFlows(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	user, err := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, a.UserID)
	if err != nil || user == nil {
		t.Fatalf("loading agent user: %v", err)
	}

	// find_user keeps agents, tagged, without a Slack id to DM.
	line := services.FormatUserLine(user)
	if !strings.Contains(line, "Promo Writer [agent]") || strings.Contains(line, "slack:") {
		t.Errorf("FormatUserLine = %q, want the [agent] tag and no slack id", line)
	}
	found, err := models.SearchUsers(w.ctx, w.pool, w.tenant.ID, "promo")
	if err != nil || len(found) != 1 || !found[0].IsAgent {
		t.Errorf("find_user should still find the agent: %+v err=%v", found, err)
	}

	// The roles matrix shows the agent, marked.
	m, err := services.NewRoleService(w.pool).Membership(w.ctx, w.admin, nil)
	if err != nil {
		t.Fatalf("membership: %v", err)
	}
	agents, people := 0, 0
	for _, u := range m.Users {
		if u.IsAgent {
			agents++
			if u.UserID != a.UserID.String() {
				t.Errorf("unexpected agent row %+v", u)
			}
		} else {
			people++
		}
	}
	if agents != 1 || people != 3 {
		t.Errorf("roles matrix: %d agents and %d people, want 1 and 3", agents, people)
	}

	// Slack is never asked about an agent, even with an empty timezone.
	if _, err := w.pool.Exec(w.ctx, `UPDATE users SET timezone = '' WHERE tenant_id = $1 AND id = $2`, w.tenant.ID, a.UserID); err != nil {
		t.Fatalf("clearing timezone: %v", err)
	}
	asked := 0
	models.RegisterUserEnricher(func(context.Context, uuid.UUID, string) (string, string, bool) {
		asked++
		return "Slack Name", "UTC", true
	})
	t.Cleanup(func() { models.RegisterUserEnricher(nil) })
	for range 2 {
		if _, err := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, a.UserID); err != nil {
			t.Fatalf("loading agent: %v", err)
		}
		if _, err := models.GetUserBySlackID(w.ctx, w.pool, w.tenant.ID, models.AgentSlackID(a.UserID)); err != nil {
			t.Fatalf("loading agent by slack id: %v", err)
		}
	}
	if asked != 0 {
		t.Errorf("the Slack profile enricher was called %d times for an agent", asked)
	}
	if u, _ := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, a.UserID); u.DisplayName == nil || *u.DisplayName != "Promo Writer" {
		t.Errorf("agent name was overwritten: %v", u.DisplayName)
	}
}
