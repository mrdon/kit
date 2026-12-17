package menu

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/web"
)

// AppName is the registry identifier, used for enablement and the URL prefix.
const AppName = "menu"

var instance *App

func init() {
	instance = &App{}
	apps.Register(instance)
}

// App is the menu-board feature app.
type App struct {
	pool    *pgxpool.Pool
	svc     *Service
	signer  *auth.SessionSigner
	fetcher *web.Fetcher
	baseURL string
	// enc unlocks the bot token 86s are posted to Slack with. Nil posts nothing.
	enc *crypto.Encryptor
	// cards files the Square check's questions. Nil files nothing.
	cards CardSurface
	// llm drafts beer descriptions. Nil switches drafting off.
	llm anthropic.Sender
}

// Init builds the service once the pool exists. Called by apps.Init.
func (a *App) Init(pool *pgxpool.Pool) {
	a.pool = pool
	a.svc = NewService(pool)
	a.registerScheduledTasks()
}

// Configure wires the console session signer, the external base URL used to
// render a board's copyable public link — the string an admin pastes into a
// kiosk board — and the encryptor for the bot token 86s are posted with.
func Configure(enc *crypto.Encryptor, signer *auth.SessionSigner, fetcher *web.Fetcher, baseURL string) {
	if instance == nil {
		return
	}
	instance.signer = signer
	instance.fetcher = fetcher
	instance.baseURL = baseURL
	instance.enc = enc
}

func (a *App) Name() string { return AppName }

// DisplayName and Description feed the admin Apps settings page — and
// implementing DescribableApp is what makes this app toggleable per tenant.
func (a *App) DisplayName() string { return "Menu boards" }
func (a *App) Description() string {
	return "Render a tap list as a full-screen page and serve it at a URL a kiosk can show."
}

// SystemPrompt tells the agent the one thing it cannot work out from the tool
// schemas: that publishing a board and putting it on a screen are two steps,
// and this app only does the first.
func (a *App) SystemPrompt() string {
	return "Menu boards render a tap list at a public URL. Publishing a board does " +
		"not put it on a screen: hand the returned URL to whoever manages the kiosk " +
		"boards, or set it as a kiosk board's URL, before saying a screen has changed."
}

// Usage reports the board count for the Apps settings page.
func (a *App) Usage(ctx context.Context, tenantID uuid.UUID) (string, error) {
	if a.pool == nil {
		return "", nil
	}
	// One menu per workspace, so the useful summary is whether it is set up
	// rather than how many there are.
	ok, err := HasBoard(ctx, a.pool, tenantID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "No tap list set", nil
	}
	return "Menu set up", nil
}

// RegisterRoutes mounts the public board page and the console's read-only API.
func (a *App) RegisterRoutes(mux apps.Mux) {
	if a.pool == nil || a.svc == nil {
		return
	}
	registerPublicRoutes(mux, a)
	if a.signer != nil {
		registerConsoleRoutes(mux, a)
		registerPrintConsoleRoutes(mux, a)
		registerPrintRoutes(mux, a)
		registerHappyHourRoutes(mux, a)
		registerGlutenReducedRoutes(mux, a)
		registerTapSignRoutes(mux, a)
		registerEightySixRoutes(mux, a)
		registerDecorRoutes(mux, a)
		registerItemsRoutes(mux, a)
		registerBeerRoutes(mux, a)
		registerDescribeRoutes(mux, a)
		registerEightySixChannelRoutes(mux, a)
	}
}

func (a *App) ToolMetas() []services.ToolMeta { return toolMetas() }

func (a *App) RegisterAgentTools(ctx context.Context, registerer any, caller *services.Caller, isAdmin bool) {
	registerAgentTools(ctx, registerer, caller, isAdmin, a)
}

func (a *App) RegisterMCPTools(pool *pgxpool.Pool, svc *services.Services) []mcpserver.ServerTool {
	return registerMCPTools(pool, svc, a)
}
