package posters

import (
	"encoding/json"
	"errors"

	"github.com/mrdon/kit/internal/tools"
)

// gateWhenOnPublishedEvent gates an agent's set_poster_on_event when the
// poster's event is published: the poster becomes the image on the website
// and in the feed. Setting one on a draft changes nothing public.
func (a *App) gateWhenOnPublishedEvent(ec *tools.ExecContext, args json.RawMessage) bool {
	if ec == nil || ec.User == nil || !ec.User.IsAgent || ec.Tenant == nil {
		return false
	}
	var in setOnEventArg
	if json.Unmarshal(args, &in) != nil {
		return false // unreadable: the handler refuses it outright
	}
	pid, err := parseID(in.PosterID, "poster_id") // as the handler reads it
	if err != nil {
		return false // as above: the handler's parse fails the same way
	}
	poster, _, err := a.loadPoster(ec.Ctx, ec.Tenant.ID, pid)
	if errors.Is(err, ErrNotFound) {
		return false // no such poster: the tool says so, nothing changes
	}
	if err != nil {
		return true // fail closed: a read that failed proves nothing is public
	}
	if poster == nil || poster.EventID == nil {
		return false
	}
	evs := a.eventsService()
	return evs == nil || evs.NeedsGate(ec.Ctx, ec.Tenant.ID, *poster.EventID)
}
