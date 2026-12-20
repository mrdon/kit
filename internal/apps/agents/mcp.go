package agents

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
)

// buildMCPTools exposes every agents tool over MCP. Admin-only tools are
// refused for other callers by the service; finish_task_run over MCP needs
// a run_id, since an MCP caller is not inside a run. handoff works as it
// does in Kit's own loop, without a Slack thread for the agent to reply
// in; a harness can equally route itself with list_agents and create_task.
func buildMCPTools(svc *AgentService) []mcpserver.ServerTool {
	out := make([]mcpserver.ServerTool, 0, len(agentTools))
	for _, meta := range agentTools {
		out = append(out, apps.MCPToolFromMeta(meta, mcpToolHandler(meta.Name, svc)))
	}
	return out
}

func mcpToolHandler(name string, svc *AgentService) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		args := toolArgs(req.GetArguments())
		if args == nil {
			args = toolArgs{}
		}
		out, err := svc.callTool(WithChangeSource(ctx, SourceMCP), caller, name, args, nil)
		if err != nil {
			return mcp.NewToolResultError(toolError(err)), nil
		}
		return mcp.NewToolResultText(out), nil
	})
}
