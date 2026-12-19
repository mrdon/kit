package sandbox

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/sandbox/proto"
	"github.com/mrdon/kit/internal/services"
)

// The console's Runners page. Admin only: a runner executes whatever the
// workspace's agents write, so who may add or cut one off is a workspace
// decision.

func registerConsoleRoutes(mux apps.Mux, a *App) {
	route := func(h http.HandlerFunc) http.Handler {
		return console.AdminJSON(a.pool, a.signer, h)
	}
	mux.Handle("GET /{slug}/api/runners", route(a.handleConsoleList))
	mux.Handle("POST /{slug}/api/runners/tokens", route(a.handleConsoleCreateToken))
	mux.Handle("POST /{slug}/api/runners/revoke", route(a.handleConsoleRevokeScope))
	mux.Handle("POST /{slug}/api/runners/{id}/revoke", route(a.handleConsoleRevoke))
}

type runnerJSON struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	State          string     `json:"state"`
	Hostname       string     `json:"hostname"`
	Version        string     `json:"version"`
	Labels         []string   `json:"labels"`
	MaxSessions    int        `json:"max_sessions"`
	Sessions       int        `json:"sessions"`
	RootMode       string     `json:"root_mode"`
	Limits         string     `json:"limits"`
	LastSeenAt     *time.Time `json:"last_seen_at"`
	TokenExpiresAt *time.Time `json:"token_expires_at"`
	CreatedAt      time.Time  `json:"created_at"`
}

func runnerToJSON(r RunnerStatus) runnerJSON {
	labels := r.Labels
	if labels == nil {
		labels = []string{}
	}
	return runnerJSON{
		ID: r.ID.String(), Name: r.Name, State: r.State, Hostname: r.Hostname, Version: r.Version,
		Labels: labels, MaxSessions: r.MaxSessions, Sessions: r.Sessions, RootMode: r.RootMode,
		Limits: r.Limits, LastSeenAt: r.LastSeenAt, TokenExpiresAt: r.TokenExpiresAt, CreatedAt: r.CreatedAt,
	}
}

// downloadJSON is one architecture's binary, for the page's links.
type downloadJSON struct {
	Arch   string `json:"arch"`
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Signed bool   `json:"signed"`
}

type listJSON struct {
	Runners []runnerJSON `json:"runners"`
	// Enabled is false when Kit has no Redis, so runners cannot connect.
	Enabled   bool           `json:"enabled"`
	Version   string         `json:"version"`
	Downloads []downloadJSON `json:"downloads"`
	SumsURL   string         `json:"sums_url"`
}

func (s *Service) downloads() []downloadJSON {
	base := strings.TrimRight(s.opts.BaseURL, "/")
	out := []downloadJSON{}
	for _, arch := range s.dist.arches() {
		m, err := s.dist.manifest(arch)
		if err != nil {
			continue
		}
		out = append(out, downloadJSON{
			Arch: arch, URL: base + proto.PathBinary + "?arch=" + arch, SHA256: m.SHA256, Signed: m.Signature != "",
		})
	}
	return out
}

func consoleError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, services.ErrForbidden):
		http.Error(w, "admin only", http.StatusForbidden)
	case errors.Is(err, ErrNoSuchRunner):
		http.Error(w, "no such runner", http.StatusNotFound)
	case errors.Is(err, errNameTaken):
		http.Error(w, errNameTaken.Error(), http.StatusConflict)
	default:
		slog.Error("runners console", "error", err)
		http.Error(w, "something went wrong", http.StatusInternalServerError)
	}
}

func (a *App) handleConsoleList(w http.ResponseWriter, r *http.Request) {
	runners, err := a.svc.List(r.Context(), auth.CallerFromContext(r.Context()))
	if err != nil {
		consoleError(w, err)
		return
	}
	out := listJSON{
		Runners: make([]runnerJSON, 0, len(runners)), Enabled: a.svc.presence != nil,
		Version: a.svc.dist.version(), Downloads: a.svc.downloads(),
		SumsURL: strings.TrimRight(a.svc.opts.BaseURL, "/") + proto.PathSums,
	}
	for _, rs := range runners {
		out.Runners = append(out.Runners, runnerToJSON(rs))
	}
	writeJSON(w, out)
}

// createTokenArgs is the body of the console's "add a runner" request.
// The console is the only place a registration token is minted.
type createTokenArgs struct {
	Name        string   `json:"name"`
	MaxSessions int      `json:"max_sessions"`
	Labels      []string `json:"labels"`
}

func (a *App) handleConsoleCreateToken(w http.ResponseWriter, r *http.Request) {
	var args createTokenArgs
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&args); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	reg, err := a.svc.CreateRegistrationToken(r.Context(), auth.CallerFromContext(r.Context()),
		NewRunner(args))
	if err != nil {
		var known bool
		for _, e := range []error{services.ErrForbidden, errNameTaken} {
			known = known || errors.Is(err, e)
		}
		if known {
			consoleError(w, err)
			return
		}
		// What is left is input validation; the message is for the admin.
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{
		"token":           reg.Token,
		"name":            reg.Runner.Name,
		"expires_at":      reg.ExpiresAt,
		"install_command": InstallCommand(a.svc.opts.BaseURL, reg.Token),
	})
}

func (a *App) handleConsoleRevoke(w http.ResponseWriter, r *http.Request) {
	if _, err := a.svc.Revoke(r.Context(), auth.CallerFromContext(r.Context()), r.PathValue("id")); err != nil {
		consoleError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *App) handleConsoleRevokeScope(w http.ResponseWriter, r *http.Request) {
	var args revokeArgs
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&args); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	n, err := a.svc.RevokeScope(r.Context(), auth.CallerFromContext(r.Context()), args.Scope)
	if err != nil {
		if errors.Is(err, services.ErrForbidden) {
			consoleError(w, err)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]int{"revoked": n})
}
