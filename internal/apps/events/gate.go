package events

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/tools"
)

// GateWhenPublished gates an agent's call of a tool that edits an event
// while that event is published: the website and the calendar feed show a
// published event, so changing it is as public as publishing it. A draft is
// edited freely. People are never gated here: they are the approvers, and
// the console and chat already show them what they are changing.
//
// eventID reads the id of the event the call is about from its input; it
// returns false when the call does not name one (the handler will say so).
func GateWhenPublished(eventID func(ec *tools.ExecContext, args json.RawMessage) (uuid.UUID, bool)) func(*tools.ExecContext, json.RawMessage) bool {
	return func(ec *tools.ExecContext, args json.RawMessage) bool {
		if ec == nil || ec.User == nil || !ec.User.IsAgent || ec.Tenant == nil {
			return false
		}
		id, ok := eventID(ec, args)
		app := Instance()
		if !ok || app == nil {
			return false
		}
		return app.EventIsPublished(ec.Ctx, ec.Tenant.ID, id)
	}
}

// EventIsPublished reports whether the event exists in the tenant and is
// published. A missing event or a read error is "not published": the tool
// then fails on its own, and nothing public changes.
func (a *App) EventIsPublished(ctx context.Context, tenantID, id uuid.UUID) bool {
	ev, err := a.svc.Get(ctx, tenantID, id)
	return err == nil && ev != nil && ev.Status == StatusPublished
}

// eventIDArg reads event_id from a call's input.
func eventIDArg(_ *tools.ExecContext, args json.RawMessage) (uuid.UUID, bool) {
	var in struct {
		EventID string `json:"event_id"`
	}
	if json.Unmarshal(args, &in) != nil {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(in.EventID)
	return id, err == nil
}
