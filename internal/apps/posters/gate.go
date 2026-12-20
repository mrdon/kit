package posters

import (
	"encoding/json"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/events"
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
		return false
	}
	pid, err := uuid.Parse(in.PosterID)
	if err != nil {
		return false
	}
	poster, _, err := a.loadPoster(ec.Ctx, ec.Tenant.ID, pid)
	if err != nil || poster == nil || poster.EventID == nil {
		return false
	}
	inst := events.Instance()
	return inst != nil && inst.EventIsPublished(ec.Ctx, ec.Tenant.ID, *poster.EventID)
}
