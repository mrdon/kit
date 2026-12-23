package console

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/admin"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/buildinfo"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/web/chrome"
	consoleweb "github.com/mrdon/kit/web/console"
)

// handleShell serves the console SPA HTML with per-workspace title and
// favicon substituted in. Every client-side route resolves to these same
// bytes; the React router takes over once loaded.
func (a *App) handleShell(w http.ResponseWriter, r *http.Request) {
	tenant := auth.TenantFromContext(r.Context())
	if tenant == nil {
		http.Error(w, "tenant not resolved", http.StatusInternalServerError)
		return
	}
	title := tenant.Name
	if title == "" {
		title = tenant.Slug
	}
	body, err := consoleweb.IndexHTML(tenant.Slug, title,
		manifestURL(tenant.Slug, auth.CallerFromContext(r.Context())))
	if err != nil {
		http.Error(w, "console not built", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	// Poster photos and logos show Drive's own thumbnails, which redirect to
	// googleusercontent.com.
	chrome.LimitImages(w, "https://drive.google.com", "https://*.googleusercontent.com")
	_, _ = w.Write(body)
}

// meResponse drives the console top bar and launcher gating. Admin
// gating is cosmetic — admin APIs 403 regardless. Workspace name/icon and
// the logout URL feed the top bar (mirrors the chrome.Header the vanilla
// pages render).
type meResponse struct {
	// Kind is "user" or "device". The shell switches on it: a device gets
	// only the screens its capabilities name, with no chat, nav or logout.
	Kind         string   `json:"kind"`
	Label        string   `json:"label"`
	Capabilities []string `json:"capabilities"`
	// Build is the server's build token. The shell re-reads /me on a timer
	// and reloads itself when this changes, so a tab left open through a
	// deploy does not keep running the old bundle (see useBuildReload).
	Build string `json:"build"`

	UserID        string   `json:"user_id"`
	DisplayName   string   `json:"display_name"`
	IsAdmin       bool     `json:"is_admin"`
	WorkspaceName string   `json:"workspace_name"`
	WorkspaceIcon string   `json:"workspace_icon_url"`
	LogoutURL     string   `json:"logout_url"`
	DisabledApps  []string `json:"disabled_apps"`
}

func (a *App) handleMe(w http.ResponseWriter, r *http.Request) {
	caller := auth.CallerFromContext(r.Context())
	tenant := auth.TenantFromContext(r.Context())
	if caller == nil || tenant == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	name := caller.Identity
	if caller.IsUser() {
		if u, err := models.GetUserByID(r.Context(), a.pool, caller.TenantID, caller.UserID); err == nil && u != nil {
			if u.DisplayName != nil && *u.DisplayName != "" {
				name = *u.DisplayName
			}
		}
	} else {
		name = caller.Label
	}
	kind := caller.Kind
	if kind == "" {
		kind = services.CallerUser
	}
	caps := caller.Capabilities
	if caps == nil {
		caps = []string{}
	}
	wsName := tenant.Name
	if wsName == "" {
		wsName = tenant.Slug
	}
	// Disabled apps drive client-side nav/launcher filtering so a turned-off
	// app's tiles and links disappear for everyone (server still 404s its
	// routes regardless). Best-effort: on error we just show everything.
	disabled := make([]string, 0)
	if set, err := apps.DisabledApps(r.Context(), caller.TenantID); err == nil {
		for name := range set {
			disabled = append(disabled, name)
		}
	}
	userID := ""
	if caller.IsUser() {
		userID = caller.UserID.String()
	}
	writeJSON(w, http.StatusOK, meResponse{
		Kind:          string(kind),
		Build:         buildinfo.Token(),
		Label:         caller.Label,
		Capabilities:  caps,
		UserID:        userID,
		DisplayName:   name,
		IsAdmin:       caller.IsAdmin,
		WorkspaceName: wsName,
		WorkspaceIcon: "/" + tenant.Slug + "/icon-192.png",
		LogoutURL:     "/" + tenant.Slug + "/logout",
		DisabledApps:  disabled,
	})
}

// integrationRow is the JSON shape the console integrations page renders.
// Mirrors admin's server-rendered view-model (internal/apps/admin/web.go).
type integrationRow struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Slug        string `json:"slug"`
	Connected   bool   `json:"connected"`
	Detail      string `json:"detail"`
	StatusError string `json:"status_error"`
	ManageURL   string `json:"manage_url"`
}

func (a *App) handleIntegrations(w http.ResponseWriter, r *http.Request) {
	tenant := auth.TenantFromContext(r.Context())
	caller := auth.CallerFromContext(r.Context())
	if tenant == nil || caller == nil {
		http.Error(w, "tenant or caller not resolved", http.StatusInternalServerError)
		return
	}

	registered := admin.Integrations()
	rows := make([]integrationRow, 0, len(registered))
	for _, integ := range registered {
		row := integrationRow{
			Name:        integ.Name(),
			Description: integ.Description(),
			Slug:        integ.Slug(),
			ManageURL:   integ.ManageURL(tenant.Slug),
		}
		status, err := integ.Status(r.Context(), caller.TenantID)
		if err != nil {
			slog.Warn("console: integration status",
				"slug", integ.Slug(), "tenant_id", caller.TenantID, "error", err)
			row.StatusError = "Could not load status."
		} else {
			row.Connected = status.Connected
			row.Detail = status.Detail
		}
		rows = append(rows, row)
	}
	writeJSON(w, http.StatusOK, rows)
}

// WriteJSON, WriteErr, PathUUID and ReadJSON are the console API's response
// and request helpers, exported so feature apps stop carrying their own
// copies (every app had one; the differences were accidental).
func WriteJSON(w http.ResponseWriter, status int, body any) { writeJSON(w, status, body) }

// WriteErr answers with the JSON {error} shape the console client reads.
func WriteErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

// PathUUID parses a {key} path value as an id, answering 400 when it is not.
func PathUUID(w http.ResponseWriter, r *http.Request, key string) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue(key))
	if err != nil {
		WriteErr(w, http.StatusBadRequest, "invalid id")
		return uuid.Nil, false
	}
	return id, true
}

// ReadJSON decodes a bounded JSON body, answering 400 when it does not parse.
func ReadJSON(w http.ResponseWriter, r *http.Request, v any, maxBytes int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		WriteErr(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
