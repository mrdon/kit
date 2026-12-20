// Package events makes Kit the source of truth for a venue's events -- public
// taproom nights, private bookings, and offsite appearances -- and derives
// everything downstream from those rows: a Google Calendar the team and the
// food partner read, and a JSON feed the website's static-site build consumes
// to generate real event pages.
//
// Three surfaces, like every other feature app: a human web UI, an admin area
// for configuration, and the same operations exposed as agent and MCP tools so
// events can be authored from the console form, from chat, or from an AI
// harness over MCP. All three call the same service methods.
//
// The one invariant worth stating up front: visibility is default-deny.
// Leaking a customer's private booking onto the public website is the worst
// failure this app can produce, so events start private, publishing is an
// explicit act, and exactly one predicate (IsPubliclyVisible) decides what may
// leave the building.
package events

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/redis/go-redis/v9"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/attachment"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// AppName is the registry name + enablement key.
const AppName = "events"

var instance *App

func init() {
	instance = &App{}
	apps.Register(instance)
}

// App is the events feature.
type App struct {
	pool   *pgxpool.Pool
	signer *auth.SessionSigner
	svc    *Service
	// enc decrypts attachment bytes; needed for event posters.
	enc *crypto.Encryptor
	// redis backs one-time poster upload grants (poster_upload.go). Optional
	// in Kit's config, so every use of it is nil-checked.
	redis *redis.Client
	// baseURL is Kit's external origin. Tools return fully-qualified upload
	// URLs from it; without it an agent would have to guess the host.
	baseURL string

	// resolveWriter overrides how the calendar client is obtained. Nil in
	// production; tests set it to inject a fake calendar. See writerFor.
	resolveWriter func(ctx context.Context, tenantID uuid.UUID) (calendarWriter, Settings, error)
}

// Instance exposes the registered app for callers that need it outside the
// registry path (cron wiring, cross-app reads).
func Instance() *App { return instance }

// Service exposes the business rules to sibling apps. The posters app reads
// events through it and sets a generated poster with the same Update the
// console form uses, so the hero attachment never has a second write path.
func (a *App) Service() *Service { return a.svc }

// Init caches the pool and builds the service. Called by apps.Init().
func (a *App) Init(pool *pgxpool.Pool) {
	a.pool = pool
	a.svc = &Service{pool: pool}
	a.installSyncHook()
	a.registerScheduledTasks()
	registerPromoTrigger()
}

// Configure wires the console session signer, the encryptor, the Redis client
// and Kit's external origin. The calendar client comes from the
// googlecalendar singleton at call time, but enc is held rather than
// decorative: posting a shift notice and listing channels for the picker both
// need a Slack client built from the tenant's bot token.
//
// rdb and baseURL are what let a tool caller attach a poster: together they
// mint the one-time upload URL in poster_upload.go. Both are nil-safe -- Redis
// is optional in Kit's config -- and their absence disables that link rather
// than breaking event authoring.
func Configure(enc *crypto.Encryptor, signer *auth.SessionSigner, rdb *redis.Client, baseURL string) {
	if instance == nil {
		return
	}
	instance.signer = signer
	instance.enc = enc
	instance.redis = rdb
	instance.baseURL = baseURL
}

// tenantSlug resolves a tenant's URL segment, needed to build a fully
// qualified link from a tool that only knows the tenant by id.
func (a *App) tenantSlug(ctx context.Context, tenantID uuid.UUID) (string, error) {
	t, err := models.GetTenantByID(ctx, a.pool, tenantID)
	if err != nil {
		return "", fmt.Errorf("resolving tenant: %w", err)
	}
	if t == nil {
		return "", errors.New("tenant not found")
	}
	return t.Slug, nil
}

// attachments builds the poster store on demand. Nil when the encryptor was
// never wired, which the handlers report rather than panicking on.
func (a *App) attachments() *attachment.Service {
	if a.pool == nil || a.enc == nil {
		return nil
	}
	return attachment.NewService(a.pool, a.enc)
}

func (a *App) Name() string { return AppName }

// DisplayName / Description make this a toggleable feature app in admin
// settings.
func (a *App) DisplayName() string { return "Events" }
func (a *App) Description() string {
	return "Author events once and sync them to Google Calendar and your website."
}

func (a *App) SystemPrompt() string { return mustRender("system_prompt.tmpl", nil) }

func (a *App) ToolMetas() []services.ToolMeta { return eventsTools }

func (a *App) RegisterAgentTools(_ context.Context, registerer any, _ *services.Caller, isAdmin bool) {
	r, ok := registerer.(*tools.Registry)
	if !ok {
		return
	}
	registerAgentTools(r, a.svc, isAdmin)
}

func (a *App) RegisterMCPTools(_ *pgxpool.Pool, _ *services.Services) []mcpserver.ServerTool {
	return buildMCPTools(a.svc)
}

// RegisterRoutes mounts the public website feed plus the console API. The feed
// authenticates with a bearer token (a site build has no Kit session); the
// console routes carry the usual session + CSRF contract, with configuration
// gated on admin at the middleware rather than in the handler.
func (a *App) RegisterRoutes(mux apps.Mux) {
	if a.pool == nil {
		return
	}
	a.registerFeedRoutes(mux)
	a.registerShopFeedRoute(mux)
	registerTopperRoutes(mux, a)
	registerSignRoutes(mux, a)
	registerScreenRoutes(mux, a)
	registerConsoleRoutes(mux, a)
	registerPosterUploadRoutes(mux, a)
	registerTopperLibraryRoutes(mux, a)
	registerSettingsRoutes(mux, a)
	registerStaffRoutes(mux, a)
	registerPromoRoutes(mux, a)
}
