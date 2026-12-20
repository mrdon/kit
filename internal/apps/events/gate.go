package events

import (
	"context"
	"encoding/json"
	"errors"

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
// returns false when the call does not name a readable one: the gate
// then stays out of it and the handler refuses the call outright.
func GateWhenPublished(eventID func(ec *tools.ExecContext, args json.RawMessage) (uuid.UUID, bool)) func(*tools.ExecContext, json.RawMessage) bool {
	return func(ec *tools.ExecContext, args json.RawMessage) bool {
		if ec == nil || ec.User == nil || !ec.User.IsAgent || ec.Tenant == nil {
			return false
		}
		id, ok := eventID(ec, args)
		if !ok {
			// The handler reads the id with the same parser and refuses
			// one it cannot read, so nothing changes: no card to file.
			return false
		}
		app := Instance()
		return app == nil || app.svc.NeedsGate(ec.Ctx, ec.Tenant.ID, id)
	}
}

// NeedsGate reports whether a change to the event must wait for a
// person: it is published, or could not be read. It fails closed on a read
// error, because "not published" is a fact only a successful read can give.
// An event that does not exist in the tenant needs no gate: the tool then
// fails on its own and nothing public changes.
func (s *Service) NeedsGate(ctx context.Context, tenantID, id uuid.UUID) bool {
	ev, err := s.Get(ctx, tenantID, id)
	if errors.Is(err, ErrNotFound) {
		return false
	}
	return err != nil || ev == nil || ev.Status == StatusPublished
}

// eventIDArg reads event_id from a call's input with the same parser the
// handlers use (spaces around the id are ignored), so the gate and the
// handler can never disagree about which event a call names.
func eventIDArg(_ *tools.ExecContext, args json.RawMessage) (uuid.UUID, bool) {
	id, _, ok := parseEventID(args)
	return id, ok
}
