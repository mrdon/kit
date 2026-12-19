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
	"errors"
	"fmt"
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
	// baseURL is Kit's public URL, for the link to the Integrations page.
	baseURL string
}

var instance *App

func init() {
	instance = &App{}
	apps.Register(instance)
	integrations.RegisterTypeSpec(typeSpec())
}

// Configure hands the app the client that checks a new key with
// Anthropic (its base URL is where the check goes, so a test client
// pointed at a stand-in server checks against that) and Kit's public URL.
func Configure(llm *anthropic.Client, baseURL string) {
	if instance == nil {
		return
	}
	instance.baseURL = baseURL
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
		RequestDelete: func(ctx context.Context, caller *services.Caller) (string, error) {
			if instance == nil {
				return "", errors.New("the Anthropic key app is not initialized")
			}
			return instance.consoleRequestClear(ctx, caller)
		},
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
// admins. Best effort: the failing call has already reported its own
// error. The briefing sends them to the console's Integrations page, not
// to Kit's chat: with a rejected key Kit can't answer a message, and that
// page replaces or removes the key without a model call.
func (a *App) notifyAdmins(ctx context.Context, n llmkeys.RejectedNotice) {
	svc := cards.ServiceForGating()
	if svc == nil || a.pool == nil {
		slog.Warn("anthropickey: no card service; admins not notified", "tenant_id", n.TenantID)
		return
	}
	admins, err := models.ListRoleMembers(ctx, a.pool, n.TenantID, models.RoleAdmin)
	if err != nil {
		slog.Error("anthropickey: listing admins to notify", "tenant_id", n.TenantID, "error", err)
	}
	var ids []uuid.UUID
	for _, u := range admins {
		if !u.IsAgent {
			ids = append(ids, u.ID)
		}
	}
	_, err = svc.CreateSystemBriefing(ctx, n.TenantID, cards.CardCreateInput{
		Title:      "Your Anthropic API key was rejected",
		Body:       a.rejectedBody(ctx, n),
		RoleScopes: []string{models.RoleAdmin},
		UserScopes: ids,
		Urgent:     true,
		Briefing:   &cards.BriefingCreateInput{Severity: cards.BriefingSeverityImportant},
	})
	if err != nil {
		slog.Error("anthropickey: notifying admins", "tenant_id", n.TenantID, "error", err)
	}
}

// rejectedBody is the briefing's text.
func (a *App) rejectedBody(ctx context.Context, n llmkeys.RejectedNotice) string {
	where := "the Integrations page in Kit's web console"
	if tenant, err := models.GetTenantByID(ctx, a.pool, n.TenantID); err == nil && tenant != nil {
		if u := llmkeys.IntegrationsURL(a.baseURL, tenant.Slug); u != "" {
			where = "the Integrations page: " + u
		}
	}
	return fmt.Sprintf("Anthropic says this workspace's API key (ending %s) is invalid or revoked, so Kit's AI is not working here: "+
		"messages to Kit, scheduled jobs and agents all fail until this is fixed. Kit does not fall back to its own key.\n\n"+
		"Fix it on %s. **Reconnect** takes a working key; **Disconnect** asks to go back to Kit's key "+
		"(an admin approves a card). Kit can't help with this in chat while the key is rejected.",
		n.KeySuffix, where)
}
