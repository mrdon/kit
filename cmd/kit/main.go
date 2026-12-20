package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/redis/go-redis/v9"

	"github.com/mrdon/kit/internal"
	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	_ "github.com/mrdon/kit/internal/apps/admin"
	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/apps/anthropickey"
	attachmentapp "github.com/mrdon/kit/internal/apps/attachment"
	_ "github.com/mrdon/kit/internal/apps/calendar"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/cogs"
	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/apps/devices"
	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/apps/events"
	"github.com/mrdon/kit/internal/apps/googlecalendar"
	"github.com/mrdon/kit/internal/apps/hoppers"
	"github.com/mrdon/kit/internal/apps/integrations"
	"github.com/mrdon/kit/internal/apps/kiosk"
	"github.com/mrdon/kit/internal/apps/menu"
	"github.com/mrdon/kit/internal/apps/posters"
	_ "github.com/mrdon/kit/internal/apps/slack"
	"github.com/mrdon/kit/internal/apps/square"
	"github.com/mrdon/kit/internal/apps/squaresales"
	"github.com/mrdon/kit/internal/apps/squareshifts"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/apps/trivia"
	"github.com/mrdon/kit/internal/apps/vault"
	widgetapp "github.com/mrdon/kit/internal/apps/widget"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/buildinfo"
	"github.com/mrdon/kit/internal/config"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/database"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/logger"
	kitmcp "github.com/mrdon/kit/internal/mcp"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/posterrender"
	"github.com/mrdon/kit/internal/sandbox"
	"github.com/mrdon/kit/internal/scheduler"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/transcribe"
	"github.com/mrdon/kit/internal/web"
	"github.com/mrdon/kit/internal/web/chrome"
)

func main() {
	logger.Init()

	slog.Info("starting kit",
		"version", buildinfo.Version,
		"commit", buildinfo.Commit,
		"build", buildinfo.Token(),
		"date", buildinfo.Date,
	)

	cfg, err := config.Load()
	if err != nil {
		slog.Error("loading config", "error", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pool, err := database.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("connecting to database", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	// Run migrations using stdlib adapter
	sqlDB := stdlib.OpenDBFromPool(pool)
	if err := database.Migrate(sqlDB); err != nil {
		slog.Error("running migrations", "error", err)
		os.Exit(1)
	}
	sqlDB.Close()

	slog.Info("migrations complete")

	// Initialize apps (lets them set up services after DB is ready)
	apps.Init(pool)

	// Encryption for bot tokens (needed by services.New below + later
	// internal.NewApp).
	enc, err := crypto.NewEncryptor(cfg.EncryptionKey)
	if err != nil {
		slog.Error("initializing encryptor", "error", err)
		os.Exit(1)
	}

	// Per-tenant Anthropic keys: from here on a tenant's work is stamped
	// with its own key if it has one (see internal/llmkeys). Before any
	// request, job or Slack event can start.
	llmkeys.Configure(pool, enc)

	// Shared services bundle, reused by the MCP server below.
	teamInfoFetcher := func(ctx context.Context, botToken string) (string, error) {
		domain, _, _, err := kitslack.NewClient(botToken).TeamInfo(ctx)
		return domain, err
	}
	svc := services.New(pool, enc, cfg.BaseURL, teamInfoFetcher)

	// Lazy user-profile enrichment. models.GetUserByID /
	// GetUserBySlackID / EnsureUserBySlackID call this enricher when a
	// user row has empty display_name or timezone — once per user
	// lifetime, persisted on success. Without it, users who haven't DM'd
	// Kit themselves would surface as raw Slack IDs in cards and digests.
	models.RegisterUserEnricher(func(ctx context.Context, tenantID uuid.UUID, slackUserID string) (string, string, bool) {
		tenant, err := models.GetTenantByID(ctx, pool, tenantID)
		if err != nil || tenant == nil {
			return "", "", false
		}
		botToken, err := enc.Decrypt(tenant.BotToken)
		if err != nil {
			return "", "", false
		}
		info, err := kitslack.NewClient(botToken).GetUserInfo(ctx, slackUserID)
		if err != nil {
			return "", "", false
		}
		return info.DisplayName, info.Timezone, true
	})
	// Anthropic client shared by the apps that need one (task, cards,
	// attachment). internal.NewApp constructs its own for the Slack
	// agent; sharing isn't worthwhile since the client is a stateless
	// HTTP wrapper.
	llm := anthropic.NewClient(cfg.AnthropicAPIKey)
	// Kit starts on the compiled-in model IDs and moves to the newest
	// release per family in the background once the Models API answers,
	// so a Claude outage never touches startup.
	llm.ResolveLatestInBackground(ctx)
	// A tenant's new key is checked with Anthropic before it is stored.
	anthropickey.Configure(llm, cfg.BaseURL)

	// PWA session signer. Prefer an explicit KIT_SESSION_SECRET; fall back
	// to deriving from ENCRYPTION_KEY (domain-separated in NewSessionSigner)
	// so Dokku deploys don't need a second secret.
	sessionSecret := cfg.SessionSecret
	if sessionSecret == "" {
		sessionSecret = cfg.EncryptionKey
	}

	// Wire the integrations app's HTTP-level deps (encryptor, base URL,
	// signing secret). Done after sessionSecret resolves so we reuse the
	// same fallback chain.
	integrations.Configure(enc, cfg.BaseURL, sessionSecret)
	email.Configure(enc)
	square.Configure(enc, cfg.SquareApplicationID, cfg.SquareApplicationSecret, cfg.SquareEnvironment)
	googlecalendar.Configure(enc)
	// Wire the todo app's resolution-suggester deps: the LLM for the
	// Haiku suggester, the JobService for spawning jobs when the user
	// taps a resolution chip, and the encryptor for decrypting the
	// tenant bot token at DM-open time.
	sessionSigner, err := auth.NewSessionSigner(sessionSecret)
	if err != nil {
		slog.Warn("session signer not configured — PWA endpoints disabled", "error", err)
		sessionSigner = nil
	} else {
		cards.Configure(
			sessionSigner,
			auth.SlackOpenIDConfig{ClientID: cfg.SlackClientID, ClientSecret: cfg.SlackClientSecret},
			cfg.BaseURL,
			cfg.Env == "dev",
		)
		cards.ConfigureTenants(svc.Tenants)
	}

	// Redis (optional — web_fetch caching)
	var rdb *redis.Client
	if cfg.RedisURL != "" {
		opts, err := redis.ParseURL(cfg.RedisURL)
		if err != nil {
			slog.Error("parsing redis URL", "error", err)
			os.Exit(1)
		}
		rdb = redis.NewClient(opts)
		if err := rdb.Ping(ctx).Err(); err != nil {
			slog.Warn("redis not available: web_fetch caching disabled, and trivia SSE fan-out is per-process "+
				"(two web containers will not see each other's frames; clients fall back to polling)", "error", err)
			rdb = nil
		} else {
			slog.Info("redis connected")
			defer rdb.Close()
		}
	}

	// Core application
	app := internal.NewApp(pool, enc, cfg.AnthropicAPIKey, cfg.BaseURL, rdb)

	// Optional voice transcription. If whisper env vars aren't set the
	// chat/transcribe endpoint returns a "not configured" error event;
	// typed chat still works without it.
	var transcriber transcribe.Transcriber
	if t, err := transcribe.New(cfg.WhisperBin, cfg.WhisperModel, cfg.FFmpegBin); err == nil {
		transcriber = t
	} else if !errors.Is(err, transcribe.ErrNotConfigured) {
		slog.Warn("whisper transcription disabled", "error", err)
	}
	cards.ConfigureChat(app.Agent, enc, transcriber)

	// The task app needs the signer (console routes), the encryptor (mail
	// triage), the JobService and LLM (resolution chips).
	task.Configure(llm, svc.Jobs, enc, sessionSigner)

	// Square shift sync needs the signer for its admin Manage page.
	squareshifts.Configure(enc, sessionSigner)
	squaresales.Configure(newSquareSalesCardAdapter(cards.ServiceForGating()))

	// Events needs the signer for its console pages. Its calendar client comes
	// from the googlecalendar singleton at call time, and it posts notices
	// with a Slack client it builds from the tenant's bot token. Redis and the
	// base URL are for one-time poster upload links, which is how a caller
	// holding a tool rather than a browser gets an image onto an event; both
	// are optional and their absence only disables that link.
	events.Configure(enc, sessionSigner, rdb, cfg.BaseURL)

	// Posters: the renderer is a Node child Kit supervises (or a service at
	// POSTER_RENDERER_URL). Stopped with the server below.
	posters.Configure(ctx, svc, enc, sessionSigner, llm, app.Agent, rdb, posters.Config{
		Renderer: posterrender.Config{
			URL: cfg.PosterRendererURL, Token: cfg.PosterRendererToken, Dir: cfg.PosterRendererDir,
			Node: cfg.PosterRendererNode, CacheDir: cfg.PosterRendererCacheDir,
		},
		DriveKey: cfg.GDriveAPIKey, PixabayKey: cfg.PixabayAPIKey, BaseURL: cfg.BaseURL,
	})
	defer posters.Instance().Shutdown()

	// Widget app needs the agent (for chat dispatch), the session signer
	// (for the Slack-OAuth-gated admin pages), and the base URL (for
	// rendering embed snippets).
	widgetapp.Configure(app.Agent, sessionSigner, cfg.BaseURL)

	// Kiosk needs the signer for its admin console API and the base URL to
	// render each board's copyable public link.
	kiosk.Configure(sessionSigner, cfg.BaseURL)
	// Device pairing mints device sessions with the same signer.
	devices.Configure(sessionSigner, cfg.BaseURL)
	// COGS serves the brewhouse iPad and the console over the same signer.
	cogs.Configure(sessionSigner)

	// Menu boards need the signer for the console's read-only board list, the
	// fetcher to pull poster images server-side (so images never travel
	// inside a tap-list update), and the base URL for the public link an
	// admin copies into a kiosk board. The board page is unauthenticated.
	menu.Configure(enc, sessionSigner, app.Fetcher, cfg.BaseURL)
	// The nightly Square check files its questions as decision cards.
	menu.ConfigureCards(&menuCardAdapter{svc: cards.ServiceForGating()})
	// Drafting beer descriptions from a few words is one model call per click.
	menu.ConfigureLLM(llm)

	// Vault uses the same CardService for both admin grant-request
	// decision cards and user-targeted security-tripwire briefings
	// (reset triggered, access granted, failed-unlock alarm). Plus
	// the session signer for HTTP routes and a deep-link signer for
	// one-shot reveal URLs posted via Slack ephemeral. Wrapped in a
	// thin adapter so the vault package doesn't import internal/apps/cards
	// directly (keeps the dep graph one-way).
	var deepLinkSigner *auth.DeepLinkSigner
	if sessionSigner != nil {
		deepLinkSigner, err = auth.NewDeepLinkSigner(sessionSecret)
		if err != nil {
			slog.Warn("deep-link signer not configured — vault reveal will fall back to OAuth login", "error", err)
			deepLinkSigner = nil
		}
	}
	vault.Configure(
		newVaultCardAdapter(cards.ServiceForGating()),
		sessionSigner,
		deepLinkSigner,
		cfg.BaseURL,
	)

	// General attachment capability: read_attachment tool + signed-token
	// serve route. Shares the encryptor and the deep-link signer; uses the
	// builder LLM client for image transcription.
	attachmentapp.Configure(enc, deepLinkSigner, llm)

	// Trivia needs the signer for the host console API, the base URL to build
	// the join link the QR code on the TV encodes, and Redis to relay live
	// snapshots between web processes. rdb may be nil -- fan-out then stays
	// per-process, which is exactly correct at web=1.
	trivia.Configure(enc, sessionSigner, cfg.BaseURL, rdb)
	// The Drive key lets the lobby video notice a new version within minutes
	// rather than the hour it takes without one.
	trivia.ConfigureExplainer(cfg.GDriveAPIKey)
	trivia.StartLive(ctx)
	hoppers.Configure(enc, sessionSigner, cfg.BaseURL, rdb)
	hoppers.StartLive(ctx)

	console.Configure(sessionSigner, enc)

	// Sandbox runners (docs/agent-sandbox.md): the /runner/ endpoints, the
	// admin tools and the console's Runners page. Runner presence lives in
	// Redis; with no Redis there are no runners, except in dev, where it is
	// kept in memory. sandbox.Default() is the agents.Sandbox for agent runs.
	sandbox.Configure(sandbox.Config{Redis: rdb, BaseURL: cfg.BaseURL, Dev: cfg.Env == "dev", Signer: sessionSigner})
	defer sandbox.Shutdown()

	// Wire the urgent-card push surface so cards created with
	// Urgent=true (today: vault's failed-unlock alarm) trigger an
	// immediate Slack DM in addition to the swipe-stack landing.
	cards.ConfigurePushNotifier(newCardsPushNotifier(pool, app.Messenger))

	// Job scheduler, fenced so an orphaned older container stands down
	// instead of running jobs on stale code.
	scheduler.ConfigureAgentLane(cfg.AgentLaneMax, cfg.AgentLanePerTenant)
	sched := scheduler.New(pool, enc, app.Agent)
	sched.SetGate(claimGate.over(startFence(ctx, pool)))

	// Gated-tool wiring (§11 of decision-cards-as-gated-tool-calls plan).
	//
	// 1. PolicyLookup: given a tool name, return its DefaultPolicy.
	//    CreateDecision uses this to stamp is_gate_artifact; ResolveDecision
	//    re-checks it at approval time to refuse tamper.
	// 2. GateCreator: CardService is the sink for auto-gated tool calls
	//    intercepted by Registry.Execute.
	// 3. ToolExecutor: called from ResolveDecision after a user approves
	//    a gated option; builds a per-caller registry and dispatches the
	//    tool with approval.WithToken(ctx, ...) so Registry.Execute lets
	//    the handler run.
	//
	// A registry built for a throwaway caller is used for the policy
	// lookup — the Def.DefaultPolicy field is the same regardless of who
	// invokes the tool, so we only need to build one at startup to snapshot
	// policies. Dynamic (builder-exposed) tools don't set DefaultPolicy,
	// so they're always PolicyAllow and safe to miss here.
	staticPolicies, ownCard := snapshotTools(ctx)
	cards.ConfigurePolicyLookup(toolPolicyLookup(staticPolicies))
	cards.ConfigureOwnCardLookup(func(name string) bool { return ownCard[name] })
	cards.ConfigureReviseHooks(map[string]cards.ReviseHook{"send_email": email.ReviseSend})
	tools.SetGateCreator(cards.ServiceForGating())
	kitmcp.SetGateCreator(cards.ServiceForGating())
	cards.ConfigureToolExecutor(buildResolveToolExecutor(pool, svc, enc, app.Fetcher, llm))

	// Card housekeeping: stuck-resolve recovery and expiry every minute,
	// the retention purge nightly. Registered here rather than in the app's
	// Init because the handlers read the cards singleton's pool.
	cards.RegisterScheduledTasks()

	// Named agents: their runs are agent_task jobs this scheduler claims,
	// so the app needs the loop and the scheduler before the first claim.
	agents.Configure(app.Agent, enc, sched, sessionSigner, cfg.BaseURL)
	wireSandbox(pool, svc, sched, enc)
	if router := agents.NewRouter(); router != nil {
		app.Agents = router
	}

	sched.Start(ctx)
	// Let ResolveDecision wake the scheduler immediately on resume so
	// workflows advance within a second of the user tapping, not up to
	// the next 60s poll.
	cards.ConfigureKicker(sched)

	// App-level periodic jobs (e.g. calendar sync)

	// Slack event handler
	slackHandler := kitslack.NewHandler(cfg.SlackSigningSecret, app.HandleSlackEvent)

	// OAuth handler
	oauthHandler := kitslack.NewOAuthHandler(cfg.SlackClientID, cfg.SlackClientSecret, pool, enc, app.HandlePostInstall)

	// MCP server + OAuth (reuses the svc bundle built above so both
	// surfaces share one services bundle).
	mcpHolder := kitmcp.NewServer(pool, svc, app.Agent, enc, sched)

	mcpHTTP := mcpserver.NewStreamableHTTPServer(mcpHolder.Server,
		mcpserver.WithHTTPContextFunc(func(ctx context.Context, r *http.Request) context.Context {
			return auth.InjectCallerFromRequest(ctx, pool, r)
		}),
	)
	oauthServer := auth.NewOAuthServer(pool, cfg.BaseURL, cfg.SlackClientID, cfg.SlackClientSecret, sessionSecret, sessionSigner)
	regHandler := auth.NewRegistrationHandler(pool)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if err := pool.Ping(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})
	mux.Handle("POST /slack/events", slackHandler)
	mux.HandleFunc("GET /slack/install", oauthHandler.HandleInstall)
	mux.HandleFunc("GET /slack/oauth/callback", oauthHandler.HandleCallback)

	// Per-tenant MCP + OAuth surface. Each Slack workspace is its own
	// authorization server at /{slug}/. Slack's redirect URI stays global
	// at /oauth/callback so the Slack app config never has to change.
	//
	// Discovery metadata (RFC 8414 / RFC 9728) lives at the ROOT under
	// /.well-known/... with the tenant slug appended as a path segment,
	// because RFCs 8414 and 9728 define the well-known prefix as always
	// starting at the origin. Clients including Claude Code's MCP SDK
	// only probe this form, not /{slug}/.well-known/... .
	//
	// OAuth endpoints (authorize/token/register) stay under /{slug}/ since
	// their URLs are advertised by the metadata documents. They're wrapped
	// in CORS middleware per the MCP auth spec — browser-based MCP
	// clients do preflight OPTIONS on DCR/token endpoints and fail if we
	// don't respond.
	tenantMW := auth.TenantFromPath(pool)
	metadataH := tenantMW(auth.CORS(http.HandlerFunc(oauthServer.HandleMetadata)))
	resourceH := tenantMW(auth.CORS(http.HandlerFunc(oauthServer.HandleResourceMetadata)))
	authorizeH := tenantMW(auth.CORS(http.HandlerFunc(oauthServer.HandleAuthorize)))
	tokenH := tenantMW(auth.CORS(http.HandlerFunc(oauthServer.HandleToken)))
	registerH := tenantMW(auth.CORS(http.HandlerFunc(regHandler.HandleRegister)))
	mux.Handle("GET /.well-known/oauth-authorization-server/{slug}", metadataH)
	mux.Handle("OPTIONS /.well-known/oauth-authorization-server/{slug}", metadataH)
	mux.Handle("GET /.well-known/oauth-protected-resource/{slug}/mcp", resourceH)
	mux.Handle("OPTIONS /.well-known/oauth-protected-resource/{slug}/mcp", resourceH)
	mux.Handle("GET /{slug}/oauth/authorize", authorizeH)
	mux.Handle("OPTIONS /{slug}/oauth/authorize", authorizeH)
	mux.Handle("POST /{slug}/oauth/token", tokenH)
	mux.Handle("OPTIONS /{slug}/oauth/token", tokenH)
	mux.Handle("POST /{slug}/oauth/register", registerH)
	mux.Handle("OPTIONS /{slug}/oauth/register", registerH)

	// Streamable HTTP uses POST for JSON-RPC, GET for the SSE stream, and
	// DELETE for session close. Each method is registered explicitly so Go's
	// ServeMux can resolve specificity vs the cards SPA's "GET /{slug}/".
	// MCPAuthGate enforces Bearer auth and returns 401 with a
	// resource_metadata pointer so clients can discover the auth server.
	mcpWrapped := tenantMW(auth.CORS(auth.MCPAuthGate(pool, cfg.BaseURL, mcpHTTP)))
	mux.Handle("POST /{slug}/mcp", mcpWrapped)
	mux.Handle("GET /{slug}/mcp", mcpWrapped)
	mux.Handle("DELETE /{slug}/mcp", mcpWrapped)
	mux.Handle("OPTIONS /{slug}/mcp", mcpWrapped)

	// Slack's OAuth callback stays global — the tenant slug rides inside
	// the signed state parameter.
	mux.HandleFunc("GET /oauth/callback", oauthServer.HandleCallback)

	// App routes
	apps.RegisterAllRoutes(mux, pool)

	// Shared chrome (header CSS) for non-card-UI HTML pages
	chrome.RegisterRoutes(mux)

	// Landing page
	mux.HandleFunc("GET /{$}", web.NewLandingHandler(cfg.BaseURL, pool))

	server := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Graceful shutdown
	shutdown := make(chan os.Signal, 1)
	signal.Notify(shutdown, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		slog.Info("listening", "port", cfg.Port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	// Waits for the HTTP drain and for agent runs that have a sandbox
	// open to save their files and hand off (shutdown.go).
	awaitShutdown(ctx, shutdown, productionSteps(server))
}
