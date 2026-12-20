// Package googledrive gives Kit agents the tenant's Google Drive files for
// month-end reports, commission, sales tax and staff checklists: list a
// folder, download a file (a Sheet or Doc is exported) into the agent's
// sandbox, and replace a file's content in place after a person approves.
//
// It is infrastructure, not a feature app, and has no credentials of its
// own. It borrows the tenant's Google service account from the
// google_calendar integration (internal/apps/googlecalendar), asking for the
// narrowest Drive scope each tool needs. A service account has no consent
// screen; the admin shares a folder or file with its email, as Editor to let
// an agent replace files in it. Poster photo sync is separate: it reads a
// public folder and is untouched.
package googledrive

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/googlecalendar"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

var instance *App

func init() {
	instance = &App{apiBase: defaultAPIBase, uploadBase: defaultUploadBase}
	apps.Register(instance)
}

// App is the Google Drive tools app.
type App struct {
	pool                *pgxpool.Pool
	apiBase, uploadBase string
}

// Instance returns the singleton app.
func Instance() *App { return instance }

// Init caches the pool. Called by apps.Init().
func (a *App) Init(pool *pgxpool.Pool) {
	a.pool = pool
	a.registerSchedule()
}

func (a *App) Name() string { return "google_drive" }

// No DisplayName/Description: infrastructure, not a feature app.

func (a *App) SystemPrompt() string { return "" }

func (a *App) ToolMetas() []services.ToolMeta { return driveTools }

// RegisterAgentTools registers the tools for admins and for named agents.
// All three are AdminOnly with AgentByGrant: an agent reaches one only when
// an admin has granted it.
func (a *App) RegisterAgentTools(_ context.Context, registerer any, caller *services.Caller, isAdmin bool) {
	r, ok := registerer.(*tools.Registry)
	if !ok || caller == nil || (!isAdmin && !caller.AgentUser) {
		return
	}
	registerDriveAgentTools(r, a)
}

func (a *App) RegisterMCPTools(_ *pgxpool.Pool, _ *services.Services) []mcpserver.ServerTool {
	return buildDriveMCPTools(a)
}

func (a *App) RegisterRoutes(_ apps.Mux) {}

// errNotConnected is the tenant having no Google service account.
var errNotConnected = errors.New("Google isn't connected for this workspace. An admin adds the Google " + //nolint:staticcheck // shown to people as written
	"service account under Integrations (Google Calendar) and shares the Drive folders with its email")

// session is the tenant's Drive access for one scope.
type session struct {
	*api
	email string
	root  string // configured root folder id, may be empty
}

func (a *App) open(ctx context.Context, tenantID uuid.UUID, scope string) (*session, error) {
	cred, err := googlecalendar.Instance().LoadCredential(ctx, tenantID, scope)
	if err != nil {
		if errors.Is(err, googlecalendar.ErrNotConfigured) || errors.Is(err, googlecalendar.ErrNotReady) {
			return nil, errNotConnected
		}
		return nil, err
	}
	root, _ := cred.Config["drive_root_folder_id"].(string)
	return &session{
		api:   &api{base: a.apiBase, uploadBase: a.uploadBase, cred: cred},
		email: cred.Email,
		root:  root,
	}, nil
}
