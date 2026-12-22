package menu

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/apps/square"
	"github.com/mrdon/kit/internal/auth"
)

// The bar iPad's "Add a beer" page: a beer pouring before it is on the
// Untappd board goes on both menus and into Square now, as a stand-in (see
// stand_ins.go), priced like a beer already on. It sits beside the
// description page and under the same grant, since a new beer usually needs
// both, and is admin for people like the descriptions are.

func registerBeerRoutes(mux apps.Mux, a *App) {
	route := func(h http.HandlerFunc) http.Handler {
		return console.RequireCapAdmin(a.pool, a.signer, auth.CapMenuPrint, h)
	}
	mux.Handle("GET /{slug}/api/menu/beers", route(a.handleGetBeers))
	mux.Handle("GET /{slug}/api/menu/beers/suggest", route(a.handleSuggestLike))
	mux.Handle("POST /{slug}/api/menu/beers", route(a.handleAddBeer))
	mux.Handle("DELETE /{slug}/api/menu/beers", route(a.handleRemoveBeer))
	mux.Handle("POST /{slug}/api/menu/beers/sync", route(a.handleSyncBeers))
}

// standInRow is one hand-added beer as the page lists it.
type standInRow struct {
	Name    string `json:"name"`
	Section string `json:"section"`
	Style   string `json:"style"`
	ABV     string `json:"abv"`
	Price   string `json:"price"`
}

// likeRow is a beer on tap whose prices a new one can copy.
type likeRow struct {
	Name    string `json:"name"`
	Section string `json:"section"`
	Style   string `json:"style"`
	ABV     string `json:"abv"`
	Price   string `json:"price"`
	// Pours are what an added beer copies, each price editable on the page.
	Pours []Pour `json:"pours"`
}

type beersPayload struct {
	Beers    []standInRow `json:"beers"`
	Like     []likeRow    `json:"like"`
	Sections []string     `json:"sections"`
	// Square says what happened in Square after an add; empty otherwise.
	Square []string `json:"square"`
}

type addBeerRequest struct {
	Name    string `json:"name"`
	Section string `json:"section"`
	Style   string `json:"style"`
	ABV     string `json:"abv"`
	Like    string `json:"like"`
	Note    string `json:"note"`
	// Prices overrides copied prices by pour label ("16oz Draft": "7.50"):
	// the copy is a starting point, adjusted by hand on the page.
	Prices map[string]string `json:"prices"`
}

func (a *App) beersPayload(ctx context.Context, tenantID uuid.UUID) (beersPayload, error) {
	out := beersPayload{Beers: []standInRow{}, Like: []likeRow{}, Sections: []string{}, Square: []string{}}
	state, err := LoadPrintState(ctx, a.pool, tenantID)
	if err != nil {
		return out, err
	}
	edits, err := LoadEdits(ctx, a.pool, tenantID)
	if err != nil {
		return out, err
	}
	for _, r := range state.Rows {
		out.Sections = addSection(out.Sections, r.Section)
		if pour, ok := r.Headline(); ok && isTap(r) {
			out.Like = append(out.Like, likeRow{
				Name: r.Name, Section: r.Section, Style: r.Style, ABV: r.ABV,
				Price: shortPrice(pour.Price), Pours: pricedPours(r),
			})
		}
	}
	for _, e := range standIns(edits.Items) {
		row := standInRow{Name: e.Name, Section: e.Section, Style: e.Style, ABV: e.ABV}
		if pour, ok := e.Headline(); ok {
			row.Price = shortPrice(pour.Price)
		}
		out.Beers = append(out.Beers, row)
		out.Sections = addSection(out.Sections, e.Section)
	}
	return out, nil
}

func (a *App) handleGetBeers(w http.ResponseWriter, r *http.Request) {
	tenant := auth.TenantFromContext(r.Context())
	out, err := a.beersPayload(r.Context(), tenant.ID)
	if err != nil {
		slog.Error("loading hand-added beers", "tenant_id", tenant.ID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleAddBeer(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenant := auth.TenantFromContext(ctx)
	var req addBeerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "could not read the request"})
		return
	}
	if err := a.addStandIn(ctx, tenant.ID, req); err != nil {
		a.writeBeerError(w, tenant.ID, err)
		return
	}
	out, err := a.beersPayload(ctx, tenant.ID)
	if err != nil {
		a.writeBeerError(w, tenant.ID, err)
		return
	}
	out.Square = a.squareAfterAdd(ctx, tenant.ID)
	writeJSON(w, http.StatusOK, out)
}

// addStandIn stores the new beer and, when one was written, its description.
func (a *App) addStandIn(ctx context.Context, tenantID uuid.UUID, req addBeerRequest) error {
	state, err := LoadPrintState(ctx, a.pool, tenantID)
	if err != nil {
		return err
	}
	edits, err := LoadEdits(ctx, a.pool, tenantID)
	if err != nil {
		return err
	}
	// Kit's own items count as on the menu, so the same beer is not added twice.
	beer, err := newStandIn(append(append([]Beer(nil), state.Rows...), edits.Items...), req)
	if err != nil {
		return err
	}
	edits.Items = append(edits.Items, beer)
	if err := SaveEdits(ctx, a.pool, tenantID, edits); err != nil {
		return err
	}
	if note := strings.TrimSpace(req.Note); note != "" {
		return SetPrintNote(ctx, a.pool, tenantID, beer.Name, note)
	}
	return nil
}

// squareAfterAdd runs the Square check now rather than at 4am, since a beer
// added from the bar is being poured tonight. It is the nightly check, which
// adds what has a right answer and files a card for the rest. Its outcome is
// reported, never an error: the beer is on the menu either way.
func (a *App) squareAfterAdd(ctx context.Context, tenantID uuid.UUID) []string {
	return a.squareNow(ctx, tenantID, "square check after adding a beer")
}

// squareNow runs the nightly Square check now and says what it changed,
// including the to-go listings, flight options and archives it took off or
// put back. A failure is reported in the list, never as an error.
//
// Runs for one tenant are coalesced: a sync that brings a beer back can land
// while someone presses the sync button, and two checks at once would each
// add the same missing item.
func (a *App) squareNow(ctx context.Context, tenantID uuid.UUID, logMsg string) []string {
	v, _, _ := squareRuns.Do(tenantID.String(), func() (any, error) {
		return a.squareNowOnce(ctx, tenantID, logMsg), nil
	})
	return v.([]string)
}

func (a *App) squareNowOnce(ctx context.Context, tenantID uuid.UUID, logMsg string) []string {
	run, err := a.checkSquare(ctx, tenantID, true)
	if errors.Is(err, square.ErrNotConfigured) {
		return []string{}
	}
	out := append(append([]string{}, run.Done...), run.Counted...)
	if err != nil {
		slog.Warn(logMsg, "tenant_id", tenantID, "error", err)
		out = append(out, "Square was not updated: "+err.Error())
	}
	return out
}

// handleSyncBeers is the page's "Sync from Untappd" button: a keg changed
// on Untappd during service, and Square should follow tonight rather than
// at 4am. The check reads Untappd first (at most once a minute), as it does
// for every run.
func (a *App) handleSyncBeers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenant := auth.TenantFromContext(ctx)
	sq := a.squareNow(ctx, tenant.ID, "square check from the sync button")
	out, err := a.beersPayload(ctx, tenant.ID)
	if err != nil {
		a.writeBeerError(w, tenant.ID, err)
		return
	}
	out.Square = sq
	writeJSON(w, http.StatusOK, out)
}

type removeBeerRequest struct {
	Name string `json:"name"`
}

// handleRemoveBeer takes a hand-added beer off both menus: added by mistake,
// or the keg is done before Untappd ever had it. Its Square item stays, as
// every drink's does when it goes off.
func (a *App) handleRemoveBeer(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenant := auth.TenantFromContext(ctx)
	var req removeBeerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "could not read the request"})
		return
	}
	edits, err := LoadEdits(ctx, a.pool, tenant.ID)
	if err != nil {
		a.writeBeerError(w, tenant.ID, err)
		return
	}
	kept := make([]Beer, 0, len(edits.Items))
	for _, e := range edits.Items {
		if !e.UntilUntappd || nameKey(e.Name) != nameKey(req.Name) {
			kept = append(kept, e)
		}
	}
	edits.Items = kept
	if err := SaveEdits(ctx, a.pool, tenant.ID, edits); err != nil {
		a.writeBeerError(w, tenant.ID, err)
		return
	}
	a.handleGetBeers(w, r)
}

func (a *App) writeBeerError(w http.ResponseWriter, tenantID uuid.UUID, err error) {
	if errors.Is(err, ErrPayloadInvalid) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": userMessage(err)})
		return
	}
	slog.Error("hand-added beers", "tenant_id", tenantID, "error", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
}

// userMessage drops the sentinel's own text from the front of an invalid
// payload error, leaving the sentence meant for the person.
func userMessage(err error) string {
	if rest, ok := strings.CutPrefix(err.Error(), ErrPayloadInvalid.Error()+": "); ok {
		return rest
	}
	return err.Error()
}
