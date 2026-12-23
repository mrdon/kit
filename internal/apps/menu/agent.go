package menu

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

func registerAgentTools(_ context.Context, registerer any, caller *services.Caller, isAdmin bool, a *App) {
	r, ok := registerer.(*tools.Registry)
	if !ok || caller == nil || a.svc == nil {
		return
	}
	// Members get the tools that are not admin only, which is set_menu_86:
	// whoever finds the keg blown is the one who should be able to say so.
	for _, meta := range toolMetas() {
		if meta.AdminOnly && !isAdmin {
			continue
		}
		var hooks tools.GateHooks
		if meta.Name == "set_menu_asset" {
			hooks = tools.FetchGate(assetURL)
			// A decision card may offer a choice of library photos, which
			// opens no address; MayFetch refuses one that would.
			hooks.OwnCard = false
		}
		r.Register(tools.Def{
			GateHooks:   hooks,
			Name:        meta.Name,
			Description: meta.Description,
			Schema:      meta.Schema,
			AdminOnly:   meta.AdminOnly,
			Handler:     agentHandler(meta.Name, a),
		})
	}
}

func agentHandler(name string, a *App) tools.HandlerFunc {
	switch name {
	case "set_menu_source":
		return handleSetSource(a)
	case "set_menu_board":
		return handleSetBoard(a)
	case "set_menu_panels":
		return handleSetPanels(a)
	case "set_menu_asset":
		return handleSetAsset(a)
	case "set_menu_print":
		return handleSetPrint()
	case "set_menu_notes":
		return handleSetNotes()
	case "get_menu_board":
		return handleGetBoard(a)
	case "set_menu_happy_hour":
		return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
			return setHappyHour(ec.Ctx, ec.Pool, a, ec.Tenant.ID, raw)
		}
	case "sync_menu_happy_hour":
		return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
			return syncHappyHourTool(ec.Ctx, a, ec.Tenant.ID, raw)
		}
	case "set_menu_gluten_reduced":
		return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
			return setGlutenReduced(ec.Ctx, ec.Pool, a, ec.Tenant.ID, raw)
		}
	case "set_menu_86":
		return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
			return setEightySix(ec.Ctx, ec.Pool, a, ec.Caller(), raw)
		}
	case "set_menu_decor":
		return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
			return setDecor(ec.Ctx, ec.Pool, a, ec.Tenant.ID, raw)
		}
	case "set_menu_items":
		return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
			return setMenuItems(ec.Ctx, ec.Pool, a, ec.Tenant.ID, raw)
		}
	case checkSquareTool:
		return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
			return checkSquareFromTool(ec.Ctx, a, ec.Tenant.ID, raw)
		}
	case applyFixTool:
		return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
			return applyFixFromTool(ec.Ctx, a, ec.Tenant.ID, raw)
		}
	default:
		return func(_ *tools.ExecContext, _ json.RawMessage) (string, error) {
			return "", fmt.Errorf("unknown menu tool: %s", name)
		}
	}
}

// decode is lenient about an absent body: several of these tools take no
// required arguments, and an agent calling them with nothing is correct.
func decode(raw json.RawMessage, into any, tool string) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("parsing %s arguments: %w", tool, err)
	}
	return nil
}

func handleSetSource(a *App) tools.HandlerFunc {
	return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
		var args setSourceArgs
		if err := decode(raw, &args, "set_menu_source"); err != nil {
			return "", err
		}
		return applySource(ec.Ctx, ec.Pool, a, ec.Tenant.ID, args)
	}
}

func handleSetBoard(a *App) tools.HandlerFunc {
	return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
		var args setBoardArgs
		if err := decode(raw, &args, "set_menu_board"); err != nil {
			return "", err
		}
		return saveBoard(ec.Ctx, ec.Pool, a, ec.Tenant.ID, args)
	}
}

func handleSetPanels(a *App) tools.HandlerFunc {
	return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
		var args setPanelsArgs
		if err := decode(raw, &args, "set_menu_panels"); err != nil {
			return "", err
		}
		return savePanels(ec.Ctx, ec.Pool, a, ec.Tenant.ID, args)
	}
}

// assetURL is the web address a set_menu_asset call would open, or "" for a
// library or stock photo, which name an id rather than an address.
func assetURL(raw json.RawMessage) string {
	src := strings.TrimSpace(tools.URLArg(raw))
	if strings.HasPrefix(src, photoRef) || strings.HasPrefix(src, stockRef) {
		return ""
	}
	return src
}

func handleSetAsset(a *App) tools.HandlerFunc {
	return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
		var args setAssetArgs
		if err := decode(raw, &args, "set_menu_asset"); err != nil {
			return "", err
		}
		if src := assetURL(raw); src != "" {
			if err := ec.MayFetch(src); err != nil {
				return "Not stored: " + err.Error(), nil
			}
		}
		// Prefer the fetcher on the exec context: it is the one the agent
		// runtime built for this request.
		f := ec.Fetcher
		if f == nil {
			f = a.fetcher
		}
		return saveAsset(ec.Ctx, ec.Pool, f, ec.Tenant.ID, args)
	}
}

func handleSetPrint() tools.HandlerFunc {
	return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
		var args setPrintArgs
		if err := decode(raw, &args, "set_menu_print"); err != nil {
			return "", err
		}
		return savePrintConfig(ec.Ctx, ec.Pool, ec.Tenant.ID, args)
	}
}

func handleSetNotes() tools.HandlerFunc {
	return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
		var args setNotesArgs
		if err := decode(raw, &args, "set_menu_notes"); err != nil {
			return "", err
		}
		return saveNotes(ec.Ctx, ec.Pool, ec.Tenant.ID, args)
	}
}

func handleGetBoard(a *App) tools.HandlerFunc {
	return func(ec *tools.ExecContext, _ json.RawMessage) (string, error) {
		return describeBoard(ec.Ctx, ec.Pool, a, ec.Tenant.ID)
	}
}
