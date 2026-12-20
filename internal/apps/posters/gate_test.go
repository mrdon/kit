package posters

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/tools"
)

// set_poster_on_event changes the image the website shows for a published
// event, so an agent's call on one waits for a person; on a draft it does
// not, and a person is never gated. A failed read gates too.
func TestSetPosterOnEvent_GatedForAnAgentOnAPublishedEvent(t *testing.T) {
	f := newFixture(t)
	ev := f.event(t)
	poster, err := createPoster(f.ctx, f.pool, f.tenant.ID, &ev.ID, "Vinyl night", nil)
	if err != nil {
		t.Fatalf("creating the poster: %v", err)
	}
	args, _ := json.Marshal(map[string]any{"poster_id": poster.ID})
	ec := func(ctx context.Context, isAgent bool, tenant uuid.UUID) *tools.ExecContext {
		return &tools.ExecContext{Ctx: ctx, Tenant: &models.Tenant{ID: tenant}, User: &models.User{ID: uuid.New(), IsAgent: isAgent}}
	}
	if f.app.gateWhenOnPublishedEvent(ec(f.ctx, true, f.tenant.ID), args) {
		t.Error("an agent's poster on a draft was gated")
	}
	if _, err := f.events.Publish(f.ctx, f.tenant.ID, ev.ID); err != nil {
		t.Fatalf("publishing: %v", err)
	}
	if !f.app.gateWhenOnPublishedEvent(ec(f.ctx, true, f.tenant.ID), args) {
		t.Error("an agent's poster on a published event was not gated")
	}
	if f.app.gateWhenOnPublishedEvent(ec(f.ctx, false, f.tenant.ID), args) {
		t.Error("a person's poster on a published event was gated")
	}
	if f.app.gateWhenOnPublishedEvent(ec(f.ctx, true, uuid.New()), args) {
		t.Error("another tenant's poster reached this event")
	}
	spaced, _ := json.Marshal(map[string]any{"poster_id": "\t" + poster.ID.String() + " "})
	if !f.app.gateWhenOnPublishedEvent(ec(f.ctx, true, f.tenant.ID), spaced) {
		t.Error("a poster id with spaces around it skipped the gate")
	}
	if f.app.gateWhenOnPublishedEvent(ec(f.ctx, true, f.tenant.ID), json.RawMessage(`{"poster_id":"nope"}`)) {
		t.Error("a poster id that cannot be read filed a card (the handler refuses it)")
	}
	dead, cancel := context.WithCancel(f.ctx)
	cancel()
	if !f.app.gateWhenOnPublishedEvent(ec(dead, true, f.tenant.ID), args) {
		t.Error("a failed read let the call through ungated")
	}
}
