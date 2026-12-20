package googledrive

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
)

func buildDriveMCPTools(a *App) []mcpserver.ServerTool {
	var out []mcpserver.ServerTool
	for _, meta := range driveTools {
		out = append(out, apps.MCPToolFromMeta(meta, driveMCPHandler(meta.Name, a)))
	}
	return out
}

func driveMCPHandler(name string, a *App) mcpserver.ToolHandlerFunc {
	if name == toolList {
		return mcpList(a)
	}
	// The workspace-bound tools: refused, and nothing is touched. drive_replace
	// has no path to the upload from here, by design (gated-tools guide).
	return mcpauth.WithCaller(func(_ context.Context, _ mcp.CallToolRequest, _ *services.Caller) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError(refusalMCP(name)), nil
	})
}

func mcpList(a *App) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		if !caller.IsAdmin {
			return mcp.NewToolResultError(errForbidden.Error()), nil
		}
		out, err := a.ListFolder(ctx, caller, ListInput{
			FolderID:     req.GetString("folder_id", ""),
			Path:         req.GetString("path", ""),
			NameContains: req.GetString("name_contains", ""),
			Limit:        req.GetInt("limit", 0),
			PageToken:    req.GetString("page_token", ""),
		})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(out), nil
	})
}
