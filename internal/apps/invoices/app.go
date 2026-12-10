// Package invoices makes Kit a client of a separate invoicing core. The
// core owns identity, delegated authority, policy, approvals, the invoice
// and payment record and the audit log; Kit only carries requests to it as
// the Slack user who asked, and shows its answers. Kit never decides who
// may do what, never computes a total, never caches a permission and never
// approves anything: refusals and remedies are relayed, approvals are a
// card that links to the core's own approval page.
//
// Wiring: one tenant-scoped integration (core URL, API key, webhook secret,
// owner) in the integrations substrate; agent and MCP tools generated from
// a snapshot of the core's operation schemas; a webhook receiver at
// /{slug}/apps/invoices/webhook; a daily attention digest.
package invoices

import (
	"context"
	"embed"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/integrations"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/prompts"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/services/messenger"
	"github.com/mrdon/kit/internal/tools"
)

// AppName is the registry name and enablement key.
const AppName = "invoices"

//go:embed prompts/*.tmpl
var promptFS embed.FS

var promptSet = prompts.MustParse(promptFS, "prompts/*.tmpl")

var instance *App

func init() {
	instance = &App{now: time.Now}
	apps.Register(instance)
	integrations.RegisterTypeSpec(typeSpec())
}

// App is the invoices app.
type App struct {
	pool       *pgxpool.Pool
	enc        *crypto.Encryptor
	signer     *auth.SessionSigner
	baseURL    string
	cards      CardSurface
	notifier   Notifier
	httpClient *http.Client
	now        func() time.Time
}

// Instance returns the singleton.
func Instance() *App { return instance }

// Init caches the pool and declares the scheduled digest.
func (a *App) Init(pool *pgxpool.Pool) {
	a.pool = pool
	a.registerScheduledTasks()
}

// Configure wires the encryptor (stored secrets), the session signer (the
// per-user connect page sits behind Kit's login), Kit's public base URL
// (download links, OAuth client id and redirect), the card surface and the
// messenger. Called once from main.go.
func Configure(enc *crypto.Encryptor, signer *auth.SessionSigner, baseURL string, cards CardSurface, m messenger.Messenger) {
	if instance == nil {
		return
	}
	instance.enc = enc
	instance.signer = signer
	instance.baseURL = baseURL
	instance.cards = cards
	instance.notifier = &slackNotifier{pool: instance.pool, enc: enc, messenger: m}
}

func (a *App) Name() string        { return AppName }
func (a *App) DisplayName() string { return "Invoices" }
func (a *App) Description() string {
	return "Draft, issue and look up invoices and payments from Slack through your invoicing core, with approvals shown as cards."
}

func (a *App) SystemPrompt() string {
	out, err := prompts.Render(promptSet, "system_prompt.tmpl", nil)
	if err != nil {
		panic(fmt.Errorf("invoices: %w", err))
	}
	return out
}

func (a *App) ToolMetas() []services.ToolMeta { return invoicesToolMetas() }

// RegisterAgentTools adds the tools only for a tenant that has connected a
// core and a caller with a Slack identity. Everyone else gets nothing:
// what a person may do is the core's call, made per request.
func (a *App) RegisterAgentTools(ctx context.Context, registerer any, caller *services.Caller, _ bool) {
	r, ok := registerer.(*tools.Registry)
	if !ok || caller == nil || caller.Identity == "" || !a.connected(ctx, caller) {
		return
	}
	registerAgentTools(r, a)
}

// connected reports whether the tenant has an invoices integration row.
func (a *App) connected(ctx context.Context, caller *services.Caller) bool {
	if a.pool == nil {
		return false
	}
	integ, err := models.GetIntegration(ctx, a.pool, caller.TenantID, Provider, AuthType, nil)
	if err != nil {
		slog.Warn("invoices: checking integration", "tenant_id", caller.TenantID, "error", err)
		return false
	}
	return integ != nil
}

func (a *App) RegisterMCPTools(_ *pgxpool.Pool, _ *services.Services) []mcpserver.ServerTool {
	return buildMCPTools(a)
}

// RegisterRoutes adds the webhook receiver and the per-user connect. The
// {slug} routes are 404'd by the enablement gate for tenants that turned
// the app off; the tenant-less callback checks enablement itself.
func (a *App) RegisterRoutes(mux apps.Mux) {
	mux.HandleFunc("POST /{slug}/apps/invoices/webhook", a.handleWebhook)
	a.registerOAuthRoutes(mux)
}
