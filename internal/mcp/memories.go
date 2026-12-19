package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
)

// memoryMCPHandler is the MCP side of a memory tool: parse, hand to the
// shared service runner, wrap its text. internal/tools/memories.go is the
// agent-loop side and does the same.
func memoryMCPHandler(name string, _ *pgxpool.Pool, svc *services.Services) mcpserver.ToolHandlerFunc {
	known := false
	for _, meta := range services.MemoryTools {
		known = known || meta.Name == name
	}
	if !known {
		return nil
	}
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		raw, err := json.Marshal(req.GetArguments())
		if err != nil {
			return mcp.NewToolResultError("Invalid arguments."), nil
		}
		args, err := services.ParseMemoryToolArgs(raw)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if name == "save_memory" && args.Scope == "" && args.MemoryID == "" && strings.EqualFold(strings.TrimSpace(args.Kind), "feedback") {
			// The default below is the whole workspace. A standing
			// instruction is never aimed there by omission.
			return mcp.NewToolResultError("A standing instruction (kind feedback) needs its `scope` spelled out: 'user', a role name, 'tenant', 'agent' or 'agent_user'."), nil
		}
		if name == "save_memory" && args.Scope == "" && args.MemoryID == "" {
			// MCP has always defaulted a save to the whole workspace; the
			// agent loop defaults to the user. Kept as it was.
			args.Scope = "tenant"
		}
		// uuid.Nil: an MCP call has no session to attribute a memory to.
		out, err := svc.Memories.RunMemoryTool(ctx, caller, name, args, uuid.Nil)
		if err != nil {
			if services.IsMemoryToolRefusal(err) {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return nil, err
		}
		return mcp.NewToolResultText(out), nil
	})
}
