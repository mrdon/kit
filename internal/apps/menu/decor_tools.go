package menu

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/services"
)

// decorToolMeta is set_menu_decor, shared by both surfaces. Any member may
// use it: turning the lights off for a private event is bar work.
func decorToolMeta() services.ToolMeta {
	keys := make([]string, 0, len(decorThemes)+2)
	keys = append(keys, DecorAuto, DecorOff)
	var themes []string
	for _, t := range decorThemes {
		keys = append(keys, t.Key)
		themes = append(themes, t.Key+" ("+t.Label+")")
	}
	return services.ToolMeta{
		Name: "set_menu_decor",
		Description: "Set the seasonal decoration along the top of the menu board: a string of lights, " +
			"hearts, shamrocks, bunting and the like. `auto` follows the calendar and shows each " +
			"theme for the days around its holiday, `off` shows none, and a theme's key shows that " +
			"one now whatever the date, until it is set back to `auto`. Themes: " +
			strings.Join(themes, ", ") + ". The wall follows within a minute. " +
			"get_menu_board shows the setting and each theme's dates.",
		Schema: services.PropsReq(map[string]any{
			"mode": map[string]any{"type": "string", "enum": keys, "description": "auto, off, or a theme's key."},
		}, "mode"),
	}
}

// setDecor is the handler both surfaces call.
func setDecor(ctx context.Context, pool *pgxpool.Pool, a *App, tenantID uuid.UUID, raw []byte) (string, error) {
	var args struct {
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("parsing set_menu_decor arguments: %w", err)
	}
	mode := strings.TrimSpace(strings.ToLower(args.Mode))
	if !validDecorMode(mode) {
		return "", fmt.Errorf("%w: unknown decoration %q; use auto, off or a theme's key", ErrPayloadInvalid, args.Mode)
	}
	if err := SaveDecor(ctx, pool, tenantID, mode); err != nil {
		return "", err
	}
	return decorSummary(mode, timeNow(), a.tenantLocation(ctx, tenantID)) + " The menu board follows within a minute.", nil
}

// decorSummary says what is set and what that shows today.
func decorSummary(mode string, now time.Time, loc *time.Location) string {
	showing := "nothing showing today"
	if t, ok := decorThemeByKey(activeDecor(mode, now, loc)); ok {
		showing = t.Label + " showing"
	}
	switch mode {
	case DecorOff:
		return "Decorations: off."
	case DecorAuto, "":
		return "Decorations: following the calendar, " + showing + "."
	}
	return "Decorations: " + showing + " until set back to the calendar."
}

// describeDecor is the setting's part of get_menu_board.
func describeDecor(ctx context.Context, pool *pgxpool.Pool, a *App, tenantID uuid.UUID) string {
	loc := a.tenantLocation(ctx, tenantID)
	mode, err := LoadDecor(ctx, pool, tenantID)
	if err != nil {
		return fmt.Sprintf("\nDecorations: could not load (%v)\n", err)
	}
	now := timeNow().In(loc)
	var b strings.Builder
	b.WriteString("\n" + decorSummary(mode, now, loc) + " (set_menu_decor)\n")
	for _, t := range decorThemes {
		from, to := t.nextWindow(now)
		fmt.Fprintf(&b, "  %s: %s, %s\n", t.Key, t.Label, whenText(from, to))
	}
	return b.String()
}
