package events

import (
	"context"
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
	dead, cancel := context.WithCancel(f.ctx)
	cancel()
	failed := ec(true, f.tenant.ID)
	failed.Ctx = dead
	if !gate(failed, args(draft.ID)) {
		t.Error("a failed read let the call through ungated")
	}
	// Spaces around the id are ignored by the handler, so by the gate.
	spaced := func(id uuid.UUID) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"event_id": " " + id.String() + "\n", "title": "x"})
		return b
	}
	if !gate(ec(true, f.tenant.ID), spaced(live.ID)) {
		t.Error("an id with spaces around it skipped the gate")
	}
	if gate(ec(true, f.tenant.ID), spaced(draft.ID)) {
		t.Error("a draft's id with spaces around it was gated")
	}
	// An id nobody can read files no card: the handler refuses it outright.
	if gate(ec(true, f.tenant.ID), json.RawMessage(`{"title":"x"}`)) || gate(ec(true, f.tenant.ID), json.RawMessage(`{"event_id":"nope"}`)) {
		t.Error("a call whose event id cannot be read filed a card")
	}
}

type haltGate struct{ tools []string }

func (g *haltGate) CreateGateCard(_ context.Context, _ *tools.ExecContext, name string, _ json.RawMessage, _ tools.GateCardPreview) (uuid.UUID, string, error) {
	g.tools = append(g.tools, name)
	return uuid.New(), "", nil
}

// Through the registry an agent's update_event and event_poster_upload_url
// on a published event stop at a card.
func TestAgentRegistry_PublishedEventEditsHalt(t *testing.T) {
	f := newSyncFixture(t)
	old := instance
	instance = f.app
	t.Cleanup(func() { instance = old })
	gate := &haltGate{}
	tools.SetGateCreator(gate)
	t.Cleanup(func() { tools.SetGateCreator(nil) })

	live := f.create(t, CreateParams{Title: "Live night"})
	if _, err := f.svc.Publish(f.ctx, f.tenant.ID, live.ID); err != nil {
		t.Fatal(err)
	}
	agent := &models.User{ID: uuid.New(), IsAgent: true}
	caller := &services.Caller{TenantID: f.tenant.ID, UserID: agent.ID, AgentUser: true}
	reg := tools.NewRegistry(f.ctx, caller, false)
	registerAgentTools(reg, f.svc, false)
	run := func(name string, id uuid.UUID) tools.ExecResult {
		in, _ := json.Marshal(map[string]any{"event_id": id, "title": "Renamed"})
		res, _ := reg.ExecuteWithResult(&tools.ExecContext{Ctx: f.ctx, Tenant: &models.Tenant{ID: f.tenant.ID}, User: agent}, name, in)
		return res
	}
	for _, name := range []string{"update_event", "event_poster_upload_url"} {
		if !run(name, live.ID).Halted {
			t.Errorf("%s on a published event did not halt for approval", name)
		}
	}
	if len(gate.tools) != 2 {
		t.Errorf("cards filed for %v, want one each for the two published-event calls", gate.tools)
	}
}
