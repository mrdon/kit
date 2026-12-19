package sandbox

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
)

func buildMCPTools(s *Service) []mcpserver.ServerTool {
	out := make([]mcpserver.ServerTool, 0, len(runnerTools))
	for _, meta := range runnerTools {
		out = append(out, apps.MCPToolFromMeta(meta, mcpHandler(meta.Name, s)))
	}
	return out
}

// mcpHandler passes the raw arguments to the same Service method the
// agent handler calls, so the two surfaces cannot drift.
func mcpHandler(name string, s *Service) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		raw, err := json.Marshal(req.GetArguments())
		if err != nil {
			return nil, fmt.Errorf("encoding arguments: %w", err)
		}
		var text string
		switch name {
		case "create_runner_registration_token":
			text, err = s.toolCreateToken(ctx, caller, raw)
		case "list_runners":
			text, err = s.toolList(ctx, caller)
		case "revoke_runner":
			text, err = s.toolRevoke(ctx, caller, raw)
		default:
			err = fmt.Errorf("unknown runner tool: %s", name)
		}
		if err != nil {
			return nil, err
		}
		return mcp.NewToolResultText(text), nil
	})
}
