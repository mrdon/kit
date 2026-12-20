package anthropickey

// One implementation of each tool, shared by the agent and MCP surfaces.
// Each surface only wraps the text that comes back, except for
// clear_anthropic_key, whose delete runs on the agent surface alone and
// only once approved (see clearKey).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/integrations"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

const (
	toolSetKey    = "set_anthropic_key"
	toolKeyStatus = "anthropic_key_status"
	toolClearKey  = llmkeys.ToolClearKey
)

// keyTools is the shared metadata. No Effect is declared, so none of
// these can ever be granted to a named agent.
var keyTools = []services.ToolMeta{
	{
		Name: toolSetKey,
		Description: "Start setting (or replacing) this workspace's own Anthropic API key, so its AI usage is billed to the workspace's " +
			"Anthropic account instead of Kit's. Returns a one-time link to a page where an admin pastes the key. " +
			"The key is never typed into chat: do not ask for it and do not accept it in a message.",
		Schema:    services.Props(map[string]any{}),
		AdminOnly: true,
	},
	{
		Name:        toolKeyStatus,
		Description: "Show which Anthropic key this workspace's AI calls use: its own (with the last four characters) or Kit's, and whether Anthropic has rejected it.",
		Schema:      services.Props(map[string]any{}),
		AdminOnly:   true,
	},
	{
		Name:        toolClearKey,
		Description: "Remove this workspace's own Anthropic API key, so its AI calls go back to Kit's key. Needs approval: it files a card for an admin to approve.",
		Schema:      services.Props(map[string]any{}),
		AdminOnly:   true,
	},
}

var errAdminOnly = errors.New("only a workspace admin can manage the Anthropic key")

// setKey mints the setup link. integrations.MintSetupURL refuses
// non-admins itself; the check here gives the clearer message.
func (a *App) setKey(ctx context.Context, caller *services.Caller) (string, error) {
	if caller == nil || !caller.IsAdmin {
		return "", errAdminOnly
	}
	url, err := integrations.MintSetupURL(ctx, caller, llmkeys.Provider, llmkeys.AuthType)
	if err != nil {
		return "", fmt.Errorf("creating the setup link: %w", err)
	}
	return "Open this link to enter the Anthropic API key. It works once and expires in 15 minutes. " +
		"Kit checks the key with Anthropic before saving it, and the key is never shown again.\n\n" + url, nil
}

// keyStatus reports the source and suffix only.
func (a *App) keyStatus(ctx context.Context, caller *services.Caller) (string, error) {
	if caller == nil || !caller.IsAdmin {
		return "", errAdminOnly
	}
	st, err := llmkeys.GetStatus(ctx, a.pool, caller.TenantID)
	if err != nil {
		return "", err
	}
	return formatStatus(st), nil
}

// formatStatus is the one rendering of a key's status, for both surfaces.
func formatStatus(st llmkeys.Status) string {
	if st.Source != anthropic.KeySourceTenant {
		return "This workspace has no Anthropic key of its own. Its AI calls use Kit's key (source: global)."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "This workspace's AI calls use its own Anthropic key (source: tenant), ending …%s, saved %s.",
		st.Suffix, st.SetAt.UTC().Format("2006-01-02"))
	if st.RejectedAt != "" {
		fmt.Fprintf(&b, "\n\nAnthropic REJECTED this key as invalid or revoked (status %d, first seen %s). AI calls for this "+
			"workspace fail until the key is replaced with set_anthropic_key or removed with clear_anthropic_key; Kit does not "+
			"fall back to its own key. The mark clears by itself if the key starts working again.",
			st.RejectedStatus, st.RejectedAt)
	}
	return b.String()
}

// clearKey deletes the key. It is reached only from the agent-surface
// handler of clear_anthropic_key, which tools.Registry dispatches only
// with an approval token on ctx. The delete underneath checks more than
// that: the token must belong to this tenant's own clear_anthropic_key
// card, mid-resolution (llmkeys.requireApprovedClear).
func (a *App) clearKey(ctx context.Context, caller *services.Caller) (string, error) {
	if caller == nil || !caller.IsAdmin {
		return "", errAdminOnly
	}
	removed, err := llmkeys.Clear(ctx, a.pool, caller.TenantID, caller.UserID, caller.IsAdmin)
	if err != nil {
		return "", err
	}
	if !removed {
		return "This workspace had no Anthropic key of its own; nothing to remove. Its AI calls use Kit's key.", nil
	}
	return "Removed this workspace's Anthropic key. Its AI calls now use Kit's key.", nil
}

// --- agent surface ---

func registerAgentTools(r *tools.Registry, isAdmin bool, a *App) {
	if !isAdmin {
		return
	}
	for _, meta := range keyTools {
		def := tools.Def{
			Name:        meta.Name,
			Description: meta.Description,
			Schema:      meta.Schema,
			AdminOnly:   true,
		}
		switch meta.Name {
		case toolSetKey:
			def.Handler = func(ec *tools.ExecContext, _ json.RawMessage) (string, error) {
				return a.setKey(ec.Ctx, ec.Caller())
			}
		case toolKeyStatus:
			def.Handler = func(ec *tools.ExecContext, _ json.RawMessage) (string, error) {
				return a.keyStatus(ec.Ctx, ec.Caller())
			}
		case toolClearKey:
			def.DefaultPolicy = tools.PolicyGate
			def.GateCardPreview = func(*tools.ExecContext, json.RawMessage) tools.GateCardPreview { return clearPreview }
			// Only the card the gate builds may approve a clear.
			def.GatePrepare = func(*tools.ExecContext, json.RawMessage) (tools.GatePlan, error) {
				return tools.GatePlan{Preview: clearPreview}, nil
			}
			def.Handler = func(ec *tools.ExecContext, _ json.RawMessage) (string, error) {
				return a.clearKey(ec.Ctx, ec.Caller())
			}
		}
		r.Register(def)
	}
}

var clearPreview = tools.GateCardPreview{
	Title:        "Remove this workspace's Anthropic API key?",
	Body:         "Kit's AI for this workspace will go back to running on Kit's own key. The stored key is deleted and can't be recovered; setting one again means pasting it in again.",
	ApproveLabel: "Remove key",
	SkipLabel:    "Keep key",
	// Only admins manage the key, so only admins see the card.
	GateScopes: tools.GateScopes{RoleScopes: []string{models.RoleAdmin}},
}

// --- MCP surface ---

func buildMCPTools(a *App) []mcpserver.ServerTool {
	out := make([]mcpserver.ServerTool, 0, len(keyTools))
	for _, meta := range keyTools {
		out = append(out, apps.MCPToolFromMeta(meta, a.mcpHandler(meta.Name)))
	}
	return out
}

func (a *App) mcpHandler(name string) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, _ mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		var (
			out string
			err error
		)
		switch name {
		case toolSetKey:
			out, err = a.setKey(ctx, caller)
		case toolKeyStatus:
			out, err = a.keyStatus(ctx, caller)
		case toolClearKey:
			out, err = a.mcpRequestClear(ctx, caller)
		default:
			err = fmt.Errorf("unknown tool %q", name)
		}
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(out), nil
	})
}

// fileClearCard files the approval card for removing the key: the same
// card the agent surface's gate files. It never deletes; the delete
// happens when an admin approves the card, through tools.Registry and
// the agent-surface handler.
func (a *App) fileClearCard(ctx context.Context, caller *services.Caller) (cardID uuid.UUID, cardURL string, err error) {
	if caller == nil || !caller.IsAdmin {
		return uuid.Nil, "", errAdminOnly
	}
	svc := cards.ServiceForGating()
	if svc == nil {
		return uuid.Nil, "", errors.New("approval cards are not configured on this server, so the key can't be cleared from here")
	}
	cardID, cardURL, err = svc.CreateGateCardForCaller(ctx, caller, toolClearKey, json.RawMessage(`{}`), clearPreview)
	if err != nil {
		return uuid.Nil, "", fmt.Errorf("creating the approval card: %w", err)
	}
	return cardID, cardURL, nil
}

// mcpRequestClear is clear_anthropic_key over MCP. MCP's own
// require_approval flag is opt-in, so the gate is forced here.
func (a *App) mcpRequestClear(ctx context.Context, caller *services.Caller) (string, error) {
	cardID, cardURL, err := a.fileClearCard(ctx, caller)
	if err != nil {
		return "", err
	}
	urlClause := ""
	if cardURL != "" {
		urlClause = " Approve it here: " + cardURL + "."
	}
	return fmt.Sprintf("%s%s requires human approval. Decision card %s was created.%s Do NOT tell the user the key was removed; say it's queued for their review.",
		tools.HaltedPrefix, toolClearKey, cardID, urlClause), nil
}

// consoleRequestClear is the console's Disconnect button for the key. It
// makes no model call, so it works when the key is rejected and Kit can't
// be asked in chat. Like MCP, it only files the card.
func (a *App) consoleRequestClear(ctx context.Context, caller *services.Caller) (string, error) {
	_, cardURL, err := a.fileClearCard(ctx, caller)
	if err != nil {
		return "", err
	}
	msg := "Removing the Anthropic key needs an admin's approval. A card has been filed in Kit's feed; the key stays in use until it is approved."
	if cardURL != "" {
		msg += " Approve it here: " + cardURL
	}
	return msg, nil
}
