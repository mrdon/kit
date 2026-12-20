package events

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// Every events tool says what it does, so an agent can be granted it: an
// unclassified tool is never offered. Anything that changes the public site,
// the calendar feed or what staff are messaged is external, and so goes
// through an approval card in an agent's run.
func TestEventTools_EveryToolIsClassified(t *testing.T) {
	external := map[string]bool{
		"publish_event": true, "unpublish_event": true, "cancel_event": true, "delete_event": true,
		"events_publish_site": true, "events_sync_now": true, "events_reconcile": true,
		"events_shift_notices": true, "set_holiday_hours": true, "remove_holiday_hours": true,
	}
	for _, m := range eventsTools {
		if m.Effect == "" {
			t.Errorf("%s has no declared effect", m.Name)
			continue
		}
		if got := m.Effect == services.EffectExternal; got != external[m.Name] {
			t.Errorf("%s: external = %v, want %v", m.Name, got, external[m.Name])
		}
	}
}

// update_event on a draft is free; on a published event an agent's call is
// gated, because the website and feed show it. People are never gated.
func TestUpdateEvent_GatedForAnAgentOnlyWhenPublished(t *testing.T) {
	f := newSyncFixture(t)
	old := instance
	instance = f.app
	t.Cleanup(func() { instance = old })

	draft := f.create(t, CreateParams{Title: "Draft night"})
	live := f.create(t, CreateParams{Title: "Live night"})
	if _, err := f.svc.Publish(f.ctx, f.tenant.ID, live.ID); err != nil {
		t.Fatalf("publishing: %v", err)
	}
	ec := func(isAgent bool, tenant uuid.UUID) *tools.ExecContext {
		return &tools.ExecContext{
			Ctx: f.ctx, Tenant: &models.Tenant{ID: tenant}, User: &models.User{ID: uuid.New(), IsAgent: isAgent},
		}
	}
	gate := GateWhenPublished(eventIDArg)
	args := func(id uuid.UUID) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"event_id": id, "title": "x"})
		return b
	}
	if gate(ec(true, f.tenant.ID), args(draft.ID)) {
		t.Error("an agent's edit of a draft was gated")
	}
	if !gate(ec(true, f.tenant.ID), args(live.ID)) {
		t.Error("an agent's edit of a published event was not gated")
	}
	if gate(ec(false, f.tenant.ID), args(live.ID)) {
		t.Error("a person's edit of a published event was gated")
	}
	if gate(ec(true, uuid.New()), args(live.ID)) {
		t.Error("an event of another tenant counted as published")
	}
	if gate(ec(true, f.tenant.ID), json.RawMessage(`{"title":"x"}`)) {
		t.Error("a call naming no event was gated")
	}
}
