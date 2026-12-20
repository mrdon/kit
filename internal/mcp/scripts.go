package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

func mcpArgs(req mcp.CallToolRequest) map[string]any {
	if args := req.GetArguments(); args != nil {
		return args
	}
	return map[string]any{}
}

// scriptMCPHandler serves the library-script tools over MCP. An MCP
// caller is never inside an agent run, so a script it runs gets a
// sandbox session of its own.
func scriptMCPHandler(name string, _ *pgxpool.Pool, svc *services.Services) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		out, err := svc.Scripts.ScriptToolCall(ctx, services.ScriptCall{Caller: caller}, name, mcpArgs(req))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(out), nil
	})
}

// approveScriptMCP is the MCP side of approve_script. Like every
// tools.PolicyGate tool here it never runs the operation: it files the
// decision card and returns HALTED. The card is the one Kit writes for
// that draft, bound to it, exactly as on the agent surface; approving it
// runs the tool through tools.Registry with the approval token.
func approveScriptMCP(svc *services.Services) mcpserver.ToolHandlerFunc {
	name := services.ApproveScriptTool.Name
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		caller := auth.CallerFromContext(ctx)
		if caller == nil {
			return mcp.NewToolResultError("not signed in"), nil
		}
		if currentGateCreator == nil {
			return mcp.NewToolResultError(name + " needs approval, and approval cards are not configured on this server."), nil
		}
		plan, err := svc.Scripts.ApprovalToolPlan(ctx, caller, mcpArgs(req), services.ViaMCP)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		preview := tools.GateCardPreview{
			Title: plan.Title, Body: plan.Body, GateScopes: tools.GateScopes{RoleScopes: plan.RoleScopes},
			ApproveLabel: "Approve script", SkipLabel: "Don't approve",
		}
		cardID, cardURL, err := currentGateCreator.CreateGateCardForCaller(ctx, caller, name, plan.Args, preview)
		if err != nil {
			return nil, fmt.Errorf("creating approval card for %q: %w", name, err)
		}
		if err := plan.Bind(ctx, cardID); err != nil {
			// A card that could never approve anything is not left behind.
			plan.Withdraw(context.WithoutCancel(ctx), cardID)
			return nil, fmt.Errorf("recording approval card for %q: %w", name, err)
		}
		return haltedMCP(name, cardID, cardURL, "Nothing has been approved yet; the version starts running when the card is approved."), nil
	}
}

func haltedMCP(tool string, cardID uuid.UUID, cardURL, after string) *mcp.CallToolResult {
	urlClause := ""
	if cardURL != "" {
		urlClause = fmt.Sprintf(" Approve it here: %s.", cardURL)
	}
	return mcp.NewToolResultText(fmt.Sprintf("%s%s requires human approval. Decision card %s was created.%s %s",
		tools.HaltedPrefix, tool, cardID, urlClause, after))
}

// approveScriptServerTool registers approve_script, gated on every call.
func approveScriptServerTool(svc *services.Services) mcpserver.ServerTool {
	meta := services.ApproveScriptTool
	schema, _ := json.Marshal(meta.Schema)
	return mcpserver.ServerTool{
		Tool:    mcp.NewToolWithRawSchema(meta.Name, meta.Description, schema),
		Handler: approveScriptMCP(svc),
	}
}

type llmHandler = func(string, *pgxpool.Pool, *services.Services, *anthropic.Client) mcpserver.ToolHandlerFunc

// withScriptJobs lets create_job and update_job schedule a library
// script. A call that sets up or changes a script job never does it
// here: it files the confirmation card services.ScriptService writes,
// for the caller alone, and returns HALTED; confirming the card runs the
// tool through tools.Registry with the approval token. A rename is
// carried out directly, and any other call goes to the ordinary handler
// (and its model call) untouched.
func withScriptJobs(next llmHandler) llmHandler {
	return func(name string, pool *pgxpool.Pool, svc *services.Services, llm *anthropic.Client) mcpserver.ToolHandlerFunc {
		inner := next(name, pool, svc, llm)
		if name != "create_job" && name != "update_job" {
			return inner
		}
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			caller := auth.CallerFromContext(ctx)
			if caller == nil {
				return inner(ctx, req)
			}
			args, d := mcpArgs(req), services.ScriptJobDefaults{}
			plan, gated, err := svc.Scripts.ScriptJobGate(ctx, caller, svc.Jobs, name, args, d, services.ViaMCP)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if gated {
				return scriptJobCardMCP(ctx, caller, name, plan)
			}
			out, handled, err := svc.Scripts.ScriptJobToolCall(ctx, caller, svc.Jobs, name, args, d)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if !handled {
				return inner(ctx, req)
			}
			return mcp.NewToolResultText(out), nil
		}
	}
}

func scriptJobCardMCP(ctx context.Context, caller *services.Caller, name string, plan services.ScriptJobPlan) (*mcp.CallToolResult, error) {
	if currentGateCreator == nil {
		return mcp.NewToolResultError("scheduling a script needs your confirmation, and approval cards are not configured on this server."), nil
	}
	preview := tools.GateCardPreview{
		Title: plan.Title, Body: plan.Body, GateScopes: tools.GateScopes{UserScopes: []uuid.UUID{plan.UserID}},
		ApproveLabel: "Confirm", SkipLabel: "Don't",
	}
	cardID, cardURL, err := currentGateCreator.CreateGateCardForCaller(ctx, caller, name, plan.Args, preview)
	if err != nil {
		return nil, fmt.Errorf("creating confirmation card for %q: %w", name, err)
	}
	return haltedMCP(name, cardID, cardURL, "Nothing has been scheduled or changed yet; it happens when you confirm the card."), nil
}
