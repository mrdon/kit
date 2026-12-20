package sandbox

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/redis/go-redis/v9"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// AppName is the registry identifier. The app declares no display name, so
// it is core infrastructure: always on, not in the Apps settings page.
const AppName = "sandbox"

var instance *App

func init() {
	instance = &App{}
	apps.Register(instance)
}

// App wires a Service into Kit: the /runner/ endpoints, the admin tools on
// both surfaces, the console API and nightly pruning.
type App struct {
	pool   *pgxpool.Pool
	signer *auth.SessionSigner

	mu  sync.Mutex
	svc *Service
}

// Init records the pool and declares the nightly prune. Called by apps.Init.
func (a *App) Init(pool *pgxpool.Pool) {
	a.pool = pool
	scheduler.RegisterScheduledTask(scheduler.ScheduledTask{
		Key:         "sandbox.prune",
		Description: "Prune sandbox runners, sessions, old kept-file versions and script runs",
		DefaultCron: "17 4 * * *",
		Run: func(ctx context.Context, job models.Job) error {
			return errors.Join(Prune(ctx, pool, job.TenantID), pruneKeptFiles(ctx, pool, job.TenantID), pruneScriptRuns(ctx, pool, job.TenantID))
		},
	})
}

// Config is what cmd/kit hands over.
type Config struct {
	// Redis holds runner presence. Nil means no runners, except in dev.
	Redis   *redis.Client
	BaseURL string
	// Dev allows runners without Redis (presence in memory) and mounts
	// the loopback-only dev registration endpoint.
	Dev    bool
	Signer *auth.SessionSigner
}

// Configure builds the Service. It must run after apps.Init and before
// routes are registered. Optional settings come from the environment:
//
//	KIT_RUNNER_DIST_DIR     runner binaries to serve (default: /usr/local/share/kit-runner, else ./dist/runner)
//	KIT_RUNNER_IMAGE_DIR    sandbox root images, <version>.tar.gz
//	KIT_RUNNER_IMAGE        default image version for sessions
//	KIT_RUNNER_MIN_VERSION  oldest runner release allowed to connect
func Configure(cfg Config) {
	if instance == nil || instance.pool == nil {
		return
	}
	var presence Presence
	switch {
	case cfg.Redis != nil:
		presence = NewRedisPresence(cfg.Redis)
	case cfg.Dev:
		presence = NewMemoryPresence()
	}
	svc := New(instance.pool, presence, Options{
		BaseURL:      cfg.BaseURL,
		MinVersion:   os.Getenv("KIT_RUNNER_MIN_VERSION"),
		DistDir:      distDir(),
		ImageDir:     os.Getenv("KIT_RUNNER_IMAGE_DIR"),
		DefaultImage: os.Getenv("KIT_RUNNER_IMAGE"),
		DevTokens:    cfg.Dev,
	})
	svc.dist.report()
	instance.mu.Lock()
	instance.svc, instance.signer = svc, cfg.Signer
	instance.mu.Unlock()
}

func distDir() string {
	if d := os.Getenv("KIT_RUNNER_DIST_DIR"); d != "" {
		return d
	}
	for _, d := range []string{"/usr/local/share/kit-runner", "dist/runner"} {
		if _, err := os.Stat(d); err == nil {
			return d
		}
	}
	return ""
}

func (a *App) service() *Service {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.svc
}

// Default returns the runner-backed Sandbox for agent runs, or nil before
// Configure. With no runner online its Open returns agents.ErrNoRunner.
func Default() agents.Sandbox {
	if instance == nil {
		return nil
	}
	if svc := instance.service(); svc != nil {
		return svc.Sandbox()
	}
	return nil
}

// Drain stops new sandbox sessions being opened: Kit is shutting down.
func Drain() {
	if instance == nil {
		return
	}
	if svc := instance.service(); svc != nil {
		svc.Drain()
	}
}

// Shutdown releases the sessions this process still drives and drops
// runner connections so the process can exit; runners reconnect to the
// next Kit on their own, with their sandboxes intact.
func Shutdown() {
	if instance == nil {
		return
	}
	if svc := instance.service(); svc != nil {
		svc.Close()
	}
}

func (a *App) Name() string { return AppName }

// SystemPrompt adds nothing: the workspace tools arrive with agent runs.
func (a *App) SystemPrompt() string { return "" }

func (a *App) ToolMetas() []services.ToolMeta { return runnerTools }

func (a *App) RegisterAgentTools(_ context.Context, registerer any, caller *services.Caller, isAdmin bool) {
	r, ok := registerer.(*tools.Registry)
	svc := a.service()
	if !ok || !isAdmin || caller == nil || svc == nil {
		return
	}
	registerAgentTools(r, svc)
}

func (a *App) RegisterMCPTools(_ *pgxpool.Pool, _ *services.Services) []mcpserver.ServerTool {
	svc := a.service()
	if svc == nil {
		return nil
	}
	return buildMCPTools(svc)
}

// RegisterRoutes mounts the runner endpoints and the console API.
func (a *App) RegisterRoutes(mux apps.Mux) {
	svc := a.service()
	if svc == nil {
		return
	}
	svc.Routes(mux)
	if a.signer != nil {
		registerConsoleRoutes(mux, a)
	}
}

// pruneKeptFiles drops a tenant's kept-file versions older than 90 days
// (never a file's current one), files deleted that long ago, and blobs no
// version references (docs/agent-sandbox.md, section 7).
func pruneKeptFiles(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) error {
	res, err := services.NewFileService(pool).Prune(ctx, tenantID, time.Now())
	if err == nil && res.Any() {
		slog.Info("pruned kept files", "tenant_id", tenantID, "versions", res.Versions, "files", res.Files, "blobs", res.Blobs)
	}
	return err
}

// pruneScriptRuns drops a tenant's library-script run log past its
// retention and closes rows a dead Kit process left running.
func pruneScriptRuns(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) error {
	n, err := services.NewScriptService(pool, services.NewFileService(pool)).PruneRuns(ctx, tenantID, time.Now())
	if n > 0 {
		slog.Info("pruned script runs", "tenant_id", tenantID, "runs", n)
	}
	return err
}
