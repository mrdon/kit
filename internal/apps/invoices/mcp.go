package invoices

import (
	"context"
	"encoding/json"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
)

// buildMCPTools exposes the same tools over Kit's MCP server. Same metadata,
// same runTool, so both surfaces send identical calls and identical text;
// only how the caller and the input arrive differs.
func buildMCPTools(a *App) []mcpserver.ServerTool {
	metas := invoicesToolMetas()
	out := make([]mcpserver.ServerTool, 0, len(metas))
	for _, meta := range metas {
		out = append(out, apps.MCPToolFromMeta(meta, mcpHandler(a, meta.Name)))
	}
	return out
}

func mcpHandler(a *App, name string) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		raw, err := json.Marshal(req.GetArguments())
		if err != nil {
			return mcp.NewToolResultError("Error: arguments are not JSON: " + err.Error()), nil
		}
		res := a.runTool(ctx, mcpInvocation(a, caller), name, raw)
		if res.Failed {
			return mcp.NewToolResultError(res.Text), nil
		}
		return mcp.NewToolResultText(res.Text), nil
	})
}

// mcpInvocation acts for the MCP caller. Only a person can act in the
// core (with their own connection, or a Slack identity Kit vouches for);
// devices and job actors carry neither.
func mcpInvocation(a *App, c *services.Caller) invocation {
	inv := invocation{
		TenantID: c.TenantID,
		Identity: Identity{AgentLabel: AgentMCP, AgentKind: KindInteractive},
		Scope:    MCPScope(c.UserID, a.now()),
	}
	if c.Kind == "" || c.Kind == services.CallerUser {
		inv.UserID = c.UserID
		inv.Identity.SlackUserID = c.Identity
	}
	return inv
}
