package menu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
)

func registerMCPTools(pool *pgxpool.Pool, _ *services.Services, a *App) []mcpserver.ServerTool {
	var out []mcpserver.ServerTool
	for _, meta := range toolMetas() {
		handler := mcpHandler(meta.Name, pool, a)
		if handler == nil {
			continue
		}
		out = append(out, apps.MCPToolFromMeta(meta, handler))
	}
	return out
}

// withBoard wraps the common shape: resolve the caller, refuse when the app
// is unconfigured, and map an error onto a tool error rather than a transport
// one so the caller reads why.
func withBoard(a *App, run func(context.Context, mcp.CallToolRequest, *services.Caller) (string, error)) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		if a.svc == nil {
			return mcp.NewToolResultError("menu app is not configured"), nil
		}
		msg, err := run(ctx, req, caller)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(msg), nil
	})
}

func mcpHandler(name string, pool *pgxpool.Pool, a *App) mcpserver.ToolHandlerFunc {
	switch name {
	case "set_menu_source":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			return applySource(ctx, pool, a, c.TenantID, setSourceArgs{BoardID: req.GetString("board_id", "")})
		})
	case "set_menu_board":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			return saveBoard(ctx, pool, a, c.TenantID, setBoardArgs{
				Name:    req.GetString("name", ""),
				Payload: req.GetString("payload", ""),
			})
		})
	case "set_menu_panels":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			args, err := panelsFromRequest(req)
			if err != nil {
				return "", err
			}
			return savePanels(ctx, pool, a, c.TenantID, args)
		})
	case "set_menu_asset":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			return saveAsset(ctx, pool, a.fetcher, c.TenantID, setAssetArgs{
				Key: req.GetString("key", ""),
				URL: req.GetString("url", ""),
			})
		})
	case "set_menu_print":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			return savePrintConfig(ctx, pool, c.TenantID, setPrintArgs{
				Payload: req.GetString("payload", ""),
			})
		})
	case "set_menu_notes":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			args, err := notesFromRequest(req)
			if err != nil {
				return "", err
			}
			return saveNotes(ctx, pool, c.TenantID, args)
		})
	case "set_menu_happy_hour", "sync_menu_happy_hour":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			// Re-encoded so both surfaces parse the exact same bytes.
			raw, err := json.Marshal(req.GetArguments())
			if err != nil {
				return "", fmt.Errorf("reading %s arguments: %w", name, err)
			}
			if name == "set_menu_happy_hour" {
				return setHappyHour(ctx, pool, a, c.TenantID, raw)
			}
			return syncHappyHourTool(ctx, a, c.TenantID, raw)
		})
	case "set_menu_gluten_reduced":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			// Re-encoded so both surfaces parse the exact same bytes.
			raw, err := json.Marshal(req.GetArguments())
			if err != nil {
				return "", fmt.Errorf("reading %s arguments: %w", name, err)
			}
			return setGlutenReduced(ctx, pool, a, c.TenantID, raw)
		})
	case "set_menu_86":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			raw, err := json.Marshal(req.GetArguments())
			if err != nil {
				return "", fmt.Errorf("reading %s arguments: %w", name, err)
			}
			return setEightySix(ctx, pool, a, c, raw)
		})
	case "set_menu_decor":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			// Re-encoded so both surfaces parse the exact same bytes.
			raw, err := json.Marshal(req.GetArguments())
			if err != nil {
				return "", fmt.Errorf("reading %s arguments: %w", name, err)
			}
			return setDecor(ctx, pool, a, c.TenantID, raw)
		})
	case "set_menu_items":
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			// Re-encoded so both surfaces parse the exact same bytes.
			raw, err := json.Marshal(req.GetArguments())
			if err != nil {
				return "", fmt.Errorf("reading %s arguments: %w", name, err)
			}
			return setMenuItems(ctx, pool, a, c.TenantID, raw)
		})
	case checkSquareTool, applyFixTool:
		return withBoard(a, func(ctx context.Context, req mcp.CallToolRequest, c *services.Caller) (string, error) {
			// Re-encoded so both surfaces parse the exact same bytes.
			raw, err := json.Marshal(req.GetArguments())
			if err != nil {
				return "", fmt.Errorf("reading %s arguments: %w", name, err)
			}
			if name == checkSquareTool {
				return checkSquareFromTool(ctx, a, c.TenantID, raw)
			}
			return applyFixFromTool(ctx, a, c.TenantID, raw)
		})
	case "get_menu_board":
		return withBoard(a, func(ctx context.Context, _ mcp.CallToolRequest, c *services.Caller) (string, error) {
			return describeBoard(ctx, pool, a, c.TenantID)
		})
	default:
		return nil
	}
}

// panelsFromRequest reads the panels argument off an MCP call.
//
// Re-encoded through json rather than cast in place, for the reason
// notesFromRequest documents: clients differ on whether a structured argument
// travels as the value itself or as a JSON string, and both are correct.
func panelsFromRequest(req mcp.CallToolRequest) (setPanelsArgs, error) {
	var args setPanelsArgs
	raw, ok := req.GetArguments()["panels"]
	if !ok {
		return args, errors.New("panels is required")
	}
	blob, err := json.Marshal(raw)
	if err != nil {
		return args, fmt.Errorf("reading panels: %w", err)
	}
	args.Panels = blob
	return args, nil
}

// notesFromRequest reads the notes map off an MCP call.
//
// The values are re-encoded and decoded through the shared arg type rather
// than being cast in place, so the MCP surface accepts exactly what the agent
// surface does -- including a client that sends the object as a JSON string,
// which several do.
func notesFromRequest(req mcp.CallToolRequest) (setNotesArgs, error) {
	var args setNotesArgs
	raw, ok := req.GetArguments()["notes"]
	if !ok {
		return args, errors.New("notes is required")
	}
	if s, isStr := raw.(string); isStr {
		if err := json.Unmarshal([]byte(s), &args.Notes); err != nil {
			return args, fmt.Errorf("parsing notes: %w", err)
		}
		return args, nil
	}
	blob, err := json.Marshal(raw)
	if err != nil {
		return args, fmt.Errorf("reading notes: %w", err)
	}
	if err := json.Unmarshal(blob, &args.Notes); err != nil {
		return args, fmt.Errorf("parsing notes: %w", err)
	}
	return args, nil
}
