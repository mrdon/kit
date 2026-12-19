// Package anthropickey lets a workspace bring its own Anthropic API key.
//
// The key is an integrations row (provider "anthropic", tenant scope,
// encrypted), entered on the integrations setup page and never typed into
// chat. This app registers that integration type with its validation,
// and the three admin tools around it. Which key a call actually uses is
// decided in internal/llmkeys and internal/anthropic; nothing here
// touches a request.
package anthropickey

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/integrations"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// App is the Anthropic-key app.
type App struct {
	pool *pgxpool.Pool
	// checker makes the live check of a new key. Set by Configure; until
	// then no key can be saved.
	checker llmkeys.KeyChecker
}

var instance *App

func init() {
	instance = &App{}
	apps.Register(instance)
	integrations.RegisterTypeSpec(typeSpec())
}

// Configure hands the app the client that checks a new key with
// Anthropic. Its base URL is where the check goes, so a test client
// pointed at a stand-in server checks against that.
func Configure(llm *anthropic.Client) {
	if instance == nil {
		return
	}
	if llm == nil {
		instance.checker = nil
		return
	}
	instance.checker = llm
}

// typeSpec is the integration type: one secret field, admins only (the
// framework's rule for tenant scope), validated before it is stored.
func typeSpec() integrations.TypeSpec {
	return integrations.TypeSpec{
		Provider:    llmkeys.Provider,
		AuthType:    llmkeys.AuthType,
		DisplayName: "Anthropic API key",
		Description: "Run this workspace's AI on your own Anthropic account, so usage is billed to you and shows in your Claude Console. Without one, Kit uses its own key.",
		Scope:       integrations.ScopeTenant,
		Fields: []integrations.FieldSpec{{
			Name:      "api_key",
			Label:     "API key",
			InputType: "password",
			Target:    integrations.TargetPrimaryToken,
			Required:  true,
			Help:      "An API key from the Claude Console (starts with sk-ant-). A Claude Pro, Max or Team sign-in token will not work.",
		}},
		Validate:       validate,
		OnChange:       llmkeys.Invalidate,
		ReenterSecrets: true,
	}
}

// validate is the TypeSpec.Validate hook: refuse anything that isn't a
// working API key, and keep the last four characters for display.
func validate(ctx context.Context, in integrations.ValidateInput) (map[string]any, error) {
	key := in.Values["api_key"]
	var checker llmkeys.KeyChecker
	if instance != nil {
		checker = instance.checker
	}
	if err := llmkeys.ValidateKey(ctx, checker, key); err != nil {
		return nil, err
	}
	return map[string]any{llmkeys.ConfigKeySuffix: anthropic.KeySuffix(key)}, nil
}

// Init caches the pool and points rejected-key notices at the admins.
func (a *App) Init(pool *pgxpool.Pool) {
	a.pool = pool
	llmkeys.SetAdminNotifier(a.notifyAdmins)
}

func (a *App) Name() string { return "anthropickey" }

// SystemPrompt is empty: admins find the tools by their descriptions.
func (a *App) SystemPrompt() string { return "" }

func (a *App) ToolMetas() []services.ToolMeta { return keyTools }

func (a *App) RegisterAgentTools(_ context.Context, registerer any, _ *services.Caller, isAdmin bool) {
	r, ok := registerer.(*tools.Registry)
	if !ok || a.pool == nil {
		return
	}
	registerAgentTools(r, isAdmin, a)
}

func (a *App) RegisterMCPTools(_ *pgxpool.Pool, _ *services.Services) []mcpserver.ServerTool {
	if a.pool == nil {
		return nil
	}
	return buildMCPTools(a)
}

func (a *App) RegisterRoutes(_ apps.Mux) {}

// notifyAdmins puts an important briefing in front of the workspace's
// admins and DMs each of them. Best effort: the failing call has already
// reported its own error.
func (a *App) notifyAdmins(ctx context.Context, tenantID uuid.UUID, title, body string) {
	svc := cards.ServiceForGating()
	if svc == nil || a.pool == nil {
		slog.Warn("anthropickey: no card service; admins not notified", "tenant_id", tenantID)
		return
	}
	admins, err := models.ListRoleMembers(ctx, a.pool, tenantID, models.RoleAdmin)
	if err != nil {
		slog.Error("anthropickey: listing admins to notify", "tenant_id", tenantID, "error", err)
	}
	var ids []uuid.UUID
	for _, u := range admins {
		if !u.IsAgent {
			ids = append(ids, u.ID)
		}
	}
	_, err = svc.CreateSystemBriefing(ctx, tenantID, cards.CardCreateInput{
		Title:      title,
		Body:       body,
		RoleScopes: []string{models.RoleAdmin},
		UserScopes: ids,
		Urgent:     true,
		Briefing:   &cards.BriefingCreateInput{Severity: cards.BriefingSeverityImportant},
	})
	if err != nil {
		slog.Error("anthropickey: notifying admins", "tenant_id", tenantID, "error", err)
	}
}
