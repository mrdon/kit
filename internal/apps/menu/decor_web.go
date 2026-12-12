package menu

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/auth"
)

// The decoration switch on the Menu page and the bar's device. Any member,
// and a paired device holding menu.decor: it is the bar's call whether the
// lights suit tonight.
func registerDecorRoutes(mux apps.Mux, a *App) {
	route := func(h http.HandlerFunc) http.Handler {
		return console.RequireCap(a.pool, a.signer, auth.CapMenuDecor, h)
	}
	mux.Handle("GET /{slug}/api/menu/decor", route(a.handleGetDecor))
	mux.Handle("PUT /{slug}/api/menu/decor", route(a.handleSaveDecor))
}

// decorThemeView is one theme as the switch lists it, with its drawing so a
// bartender can see what they are picking.
type decorThemeView struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	When    string `json:"when"`
	Preview string `json:"preview"`
}

// decorPayload is the wire shape: the setting, what it shows today, and the
// themes to pick from.
type decorPayload struct {
	Mode   string           `json:"mode"`
	Active string           `json:"active"`
	Themes []decorThemeView `json:"themes"`
}

func decorPayloadFor(mode string, now time.Time, loc *time.Location) decorPayload {
	out := decorPayload{Mode: mode, Active: activeDecor(mode, now, loc)}
	for _, t := range decorThemes {
		from, to := t.nextWindow(now.In(loc))
		out.Themes = append(out.Themes, decorThemeView{
			Key: t.Key, Label: t.Label, When: whenText(from, to), Preview: decorURIs[t.Key],
		})
	}
	return out
}

func (a *App) handleGetDecor(w http.ResponseWriter, r *http.Request) {
	tenant := auth.TenantFromContext(r.Context())
	mode, err := LoadDecor(r.Context(), a.pool, tenant.ID)
	if err != nil {
		slog.Error("loading menu decoration", "tenant_id", tenant.ID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, decorPayloadFor(mode, timeNow(), locationOf(tenant.Timezone)))
}

func (a *App) handleSaveDecor(w http.ResponseWriter, r *http.Request) {
	tenant := auth.TenantFromContext(r.Context())
	var body struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "could not read the setting: " + err.Error()})
		return
	}
	if !validDecorMode(body.Mode) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown decoration " + body.Mode})
		return
	}
	if err := SaveDecor(r.Context(), a.pool, tenant.ID, body.Mode); err != nil {
		slog.Error("saving menu decoration", "tenant_id", tenant.ID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	a.handleGetDecor(w, r)
}
