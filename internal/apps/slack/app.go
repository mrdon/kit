package slack

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

func init() {
	apps.Register(&SlackApp{})
}

// SlackApp provides Slack channel message search.
type SlackApp struct {
	svc *SlackChannelService
}

// Init sets up the service after DB is available.
func (a *SlackApp) Init(pool *pgxpool.Pool) {
	a.svc = &SlackChannelService{pool: pool}
}

func (a *SlackApp) Name() string { return "slack" }

// DisplayName and Description feed the admin Apps settings page.
func (a *SlackApp) DisplayName() string { return "Slack search" }
func (a *SlackApp) Description() string { return "Search messages in configured Slack channels." }

func (a *SlackApp) SystemPrompt() string {
	return mustRender("system_prompt.tmpl", nil)
}

func (a *SlackApp) ToolMetas() []services.ToolMeta {
	return slackTools
}

func (a *SlackApp) RegisterAgentTools(_ context.Context, registerer any, _ *services.Caller, isAdmin bool) {
	r := registerer.(*tools.Registry)
	registerSlackAgentTools(r, isAdmin, a.svc)
}

func (a *SlackApp) RegisterMCPTools(pool *pgxpool.Pool, svc *services.Services) []mcpserver.ServerTool {
	return buildSlackMCPTools(pool, svc, a.svc)
}

func (a *SlackApp) RegisterRoutes(_ apps.Mux) {}

var slackTools = []services.ToolMeta{
	{
		Name:        "configure_slack_channel",
		Description: "Add a Slack channel for message search. The bot must already be invited to the channel. Specify role_scopes to restrict access.",
		AdminOnly:   true,
		Schema: services.PropsReq(map[string]any{
			"channel_id":   services.Field("string", "Slack channel ID (e.g. C1234567890)"),
			"channel_name": services.Field("string", "Channel name (e.g. general). Auto-detected if possible."),
			"role_scopes":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Role names that can access this channel. Empty = all users in tenant."},
		}, "channel_id"),
	},
	{
		Name:        "list_slack_channels",
		Effect:      services.EffectRead,
		Description: "List Slack channels configured for message search that you have access to.",
		Schema:      services.Props(map[string]any{}),
	},
	{
		Name:        "get_slack_messages",
		Effect:      services.EffectRead,
		Description: "Get messages from a configured Slack channel. Supports keyword filtering, date range, and cursor-based paging.",
		Schema: services.PropsReq(map[string]any{
			"channel_id": services.Field("string", "Slack channel ID to read from"),
			"query":      services.Field("string", "Optional keyword to filter messages (case-insensitive)"),
			"after":      services.Field("string", "Only messages after this date (YYYY-MM-DD). Defaults to last 24 hours."),
			"cursor":     services.Field("string", "Pagination cursor from a previous get_slack_messages result"),
		}, "channel_id"),
	},
}
