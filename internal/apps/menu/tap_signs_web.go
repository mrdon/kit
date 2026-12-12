package menu

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/auth"
)

// The tap signs page: pick the taps, print their signs.
//
// All of it sits behind menu.print, the bar's printing grant, so a device that
// can print the menu can print signs without being paired again. That covers
// the corner marks too: they only mark the signs, and the people who know which
// glass a beer goes in are the ones behind the bar.

// tapSignMarkKey is the menu asset drawn on every sign. Upload the venue's
// mark under this key with set_menu_asset; without one, signs print without it.
const tapSignMarkKey = "tap-sign-mark"

func registerTapSignRoutes(mux apps.Mux, a *App) {
	route := func(h http.HandlerFunc) http.Handler {
		return console.RequireCap(a.pool, a.signer, auth.CapMenuPrint, h)
	}
	mux.Handle("GET /{slug}/api/menu/tap-signs", route(a.handleGetTapSigns))
	mux.Handle("PUT /{slug}/api/menu/tap-signs/corner", route(a.handleSaveCorner))
	mux.Handle("GET /{slug}/menu/tap-signs.pdf",
		console.RequireCapPage(a.pool, a.signer, auth.CapMenuPrint, a.handleTapSignsPDF))
}

// tapSignsPayload is the picker's state: today's taps, each with its corner.
type tapSignsPayload struct {
	Taps []tapSignTap `json:"taps"`
}

// boardTaps is the stored tap list, or none.
func (a *App) boardTaps(ctx context.Context, tenantID uuid.UUID) *Board {
	if row, err := GetBoard(ctx, a.pool, tenantID); err == nil && row != nil {
		if board, perr := ParseBoard(row.Payload); perr == nil {
			return board
		}
	}
	return &Board{}
}

func (a *App) tapSignsPayload(ctx context.Context, tenantID uuid.UUID) (*tapSignsPayload, error) {
	marks, err := LoadCornerMarks(ctx, a.pool, tenantID)
	if err != nil {
		return nil, err
	}
	return &tapSignsPayload{Taps: tapSignTaps(a.boardTaps(ctx, tenantID), marks)}, nil
}

func (a *App) handleGetTapSigns(w http.ResponseWriter, r *http.Request) {
	tenant := auth.TenantFromContext(r.Context())
	out, err := a.tapSignsPayload(r.Context(), tenant.ID)
	if err != nil {
		slog.Error("loading tap signs", "tenant_id", tenant.ID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleSaveCorner sets one beer's corner. The size it is compared against is read from
// the board here, not taken from the client, so a stale page cannot store a
// mark against a size the beer no longer pours at.
func (a *App) handleSaveCorner(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenant := auth.TenantFromContext(ctx)
	var body struct {
		Name  string `json:"name"`
		Glass string `json:"glass"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&body); err != nil ||
		strings.TrimSpace(body.Name) == "" || !validCorner(body.Glass) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name the beer, and blank, size or tulip"})
		return
	}
	size := ""
	for _, t := range a.boardTaps(ctx, tenant.ID).Taps {
		if nameKey(t.Name) == nameKey(body.Name) {
			size = t.Size
		}
	}
	marks, err := LoadCornerMarks(ctx, a.pool, tenant.ID)
	if err == nil {
		err = SaveCornerMarks(ctx, a.pool, tenant.ID, setCornerMark(marks, body.Name, size, body.Glass))
	}
	if err != nil {
		slog.Error("saving tap sign corner", "tenant_id", tenant.ID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	a.handleGetTapSigns(w, r)
}

// handleTapSignsPDF prints what the request names: n and c repeated in
// step (name, corner), and blank for a count of write-in signs. Nothing is
// looked up but the mark, so the paper says exactly what the picker showed.
func (a *App) handleTapSignsPDF(w http.ResponseWriter, r *http.Request) {
	tenant := auth.TenantFromContext(r.Context())
	if tenant == nil {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	blanks := 0
	if s := q.Get("blank"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			http.Error(w, "blank must be a number", http.StatusBadRequest)
			return
		}
		blanks = n
	}
	signs, err := parseTapSigns(q["n"], q["c"], blanks)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), printTimeout)
	defer cancel()
	var mark []byte
	if asset, err := loadPrintAsset(ctx, a.pool, tenant.ID, tapSignMarkKey); err == nil &&
		imageKind(asset.Mime) == "PNG" {
		mark = asset.Bytes
	}

	// To memory first, so a failure is an error page rather than half a PDF.
	var buf bytes.Buffer
	if err := RenderTapSigns(signs, mark, &buf); err != nil {
		slog.Error("tap signs: rendering", "tenant_id", tenant.ID, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition",
		`inline; filename="tap-signs-`+time.Now().Format("2006-01-02")+`.pdf"`)
	w.Header().Set("Cache-Control", "no-store, must-revalidate")
	if _, err := w.Write(buf.Bytes()); err != nil {
		slog.Warn("tap signs: writing response", "tenant_id", tenant.ID, "error", err)
	}
}
