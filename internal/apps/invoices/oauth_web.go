package invoices

import (
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
)

//go:embed templates/connect_result.html
var templateFS embed.FS

var resultTmpl = template.Must(template.ParseFS(templateFS, "templates/connect_result.html"))

// registerOAuthRoutes mounts the per-user connect:
//
//   - GET /oauth/invoices/client.json: Kit's Client ID Metadata Document
//     (public; the core fetches it);
//   - GET /{slug}/apps/invoices/connect: behind Kit's login, starts a
//     connect for the signed-in person;
//   - GET /oauth/invoices/callback: the core's redirect back (exact URI).
func (a *App) registerOAuthRoutes(mux apps.Mux) {
	mux.HandleFunc("GET "+clientMetadataPath, a.handleClientMetadata)
	mux.HandleFunc("GET "+callbackPath, a.handleCallback)
	if a.signer != nil {
		mux.Handle("GET /{slug}/apps/invoices/connect", console.PageRoute(a.pool, a.signer, a.handleConnect))
	}
}

func (a *App) handleClientMetadata(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_ = json.NewEncoder(w).Encode(a.clientMetadata())
}

// handleConnect sends the signed-in person to the core to connect.
func (a *App) handleConnect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenant := auth.TenantFromContext(ctx)
	caller := auth.CallerFromContext(ctx)
	if tenant == nil || caller == nil || !caller.IsUser() || caller.UserID == uuid.Nil {
		http.NotFound(w, r)
		return
	}
	start, err := a.beginConnect(ctx, tenant.ID, caller.UserID)
	if err != nil {
		slog.Warn("invoices: starting connect", "tenant_id", tenant.ID, "error", err)
		a.renderResult(w, http.StatusServiceUnavailable, resultPage{Title: "Can't connect yet",
			Message: notConnectedText(err), BackURL: "/" + tenant.Slug + "/web/"})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: flowCookie, Value: start.BrowserNonce, Path: flowCookiePath,
		MaxAge: int(flowTTL.Seconds()), HttpOnly: true, Secure: a.usesCIMD(), SameSite: http.SameSiteLaxMode})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, start.AuthorizeURL, http.StatusFound)
}

// handleCallback finishes a connect. The query carries the code: the page
// sets no-referrer and nothing here logs the URL.
func (a *App) handleCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	nonce := ""
	if c, err := r.Cookie(flowCookie); err == nil {
		nonce = c.Value
	}
	http.SetCookie(w, &http.Cookie{Name: flowCookie, Value: "", Path: flowCookiePath, MaxAge: -1, HttpOnly: true,
		Secure: a.usesCIMD(), SameSite: http.SameSiteLaxMode})
	p := callbackFrom(r.URL.Query())
	if tenantID, ok := stateTenant(p.State); ok && !apps.IsEnabled(ctx, tenantID, AppName) {
		http.NotFound(w, r)
		return
	}
	done, err := a.finishConnect(ctx, p, nonce)
	var ce *connectError
	switch {
	case errors.As(err, &ce):
		a.renderResult(w, http.StatusBadRequest, resultPage{Title: "Not connected", Message: ce.msg})
	case err != nil:
		slog.Error("invoices: finishing connect", "error", err)
		a.renderResult(w, http.StatusInternalServerError, resultPage{Title: "Not connected",
			Message: "Something went wrong on Kit's side. Start again from Kit."})
	default:
		page := resultPage{OK: true, Title: "Invoicing connected",
			Message: "Kit now acts as you in the invoicing core, within what you just allowed. You can close this tab."}
		if t, err := models.GetTenantByID(ctx, a.pool, done.TenantID); err == nil && t != nil {
			page.BackURL = "/" + t.Slug + "/web/"
		}
		a.renderResult(w, http.StatusOK, page)
	}
}

type resultPage struct {
	OK      bool
	Title   string
	Message string
	BackURL string
}

func (a *App) renderResult(w http.ResponseWriter, status int, p resultPage) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	w.WriteHeader(status)
	if err := resultTmpl.Execute(w, p); err != nil {
		slog.Error("invoices: rendering connect result", "error", err)
	}
}
