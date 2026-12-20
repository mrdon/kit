package square

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

func registerSquareAgentTools(r *tools.Registry, a *App) {
	for _, meta := range squareTools {
		r.Register(tools.Def{
			Name:         meta.Name,
			Description:  meta.Description,
			Schema:       meta.Schema,
			AdminOnly:    meta.AdminOnly,
			AgentByGrant: meta.AgentByGrant,
			Handler:      squareAgentHandler(meta.Name, a),
		})
	}
}

func squareAgentHandler(name string, a *App) tools.HandlerFunc {
	switch name {
	case "square_list_shifts":
		return handleListShifts(a)
	case "square_sales_report":
		return handleSalesReport(a)
	default:
		return func(_ *tools.ExecContext, _ json.RawMessage) (string, error) {
			return "", fmt.Errorf("unknown square tool: %s", name)
		}
	}
}

func handleListShifts(a *App) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		var inp struct {
			Start  string `json:"start"`
			End    string `json:"end"`
			SaveTo string `json:"save_to"`
		}
		if err := json.Unmarshal(input, &inp); err != nil {
			return "", fmt.Errorf("parsing input: %w", err)
		}
		caller := ec.Caller()
		if err := services.CheckAgentByGrant(ec.Ctx, caller); err != nil {
			return "Error: " + err.Error(), nil
		}
		start, end, err := resolveRange(caller.Timezone, inp.Start, inp.End)
		if err != nil {
			return "Error: " + err.Error(), nil
		}
		shifts, err := a.ListPublishedShifts(ec.Ctx, caller.TenantID, start, end)
		if err != nil {
			if errors.Is(err, ErrNotConfigured) {
				return "Square isn't connected yet. Configure the Square integration first.", nil
			}
			if errors.Is(err, ErrNotReady) {
				return "Square app credentials aren't configured on this server.", nil
			}
			return "Error: " + err.Error(), nil
		}
		if inp.SaveTo != "" {
			return saveShifts(ec, inp.SaveTo, shifts)
		}
		return formatShifts(shifts), nil
	}
}

// saveShifts writes the shifts, as JSON, into the run's workspace and
// returns the summary in place of the list.
func saveShifts(ec *tools.ExecContext, path string, shifts []EnrichedShift) (string, error) {
	data, err := json.MarshalIndent(shifts, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encoding shifts: %w", err)
	}
	return tools.SaveResult(ec, path, data, services.SaveFormatJSON)
}

func handleSalesReport(a *App) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		var inp reportInput
		if err := json.Unmarshal(input, &inp); err != nil {
			return "", fmt.Errorf("parsing input: %w", err)
		}
		rep, err := a.SalesReport(ec.Ctx, ec.Caller(), inp)
		if err != nil {
			return "Error: " + err.Error(), nil
		}
		if inp.SaveTo == "" {
			return rep.Text(), nil
		}
		data, err := rep.CSV()
		if err != nil {
			return "", err
		}
		summary, err := tools.SaveResult(ec, inp.SaveTo, data, services.SaveFormatCSV)
		if err != nil {
			return "", err
		}
		return rep.Header() + "\n" + summary + "\n" + rep.Totals() + "\n" + UntrustedNote, nil
	}
}
