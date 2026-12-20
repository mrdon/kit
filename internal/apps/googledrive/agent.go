package googledrive

import (
	"encoding/json"
	"fmt"

	"github.com/mrdon/kit/internal/scripts"
	"github.com/mrdon/kit/internal/tools"
)

func registerDriveAgentTools(r *tools.Registry, a *App) {
	for _, meta := range driveTools {
		def := tools.Def{
			Name:         meta.Name,
			Description:  meta.Description,
			Schema:       meta.Schema,
			AdminOnly:    meta.AdminOnly,
			AgentByGrant: meta.AgentByGrant,
			Handler:      driveAgentHandler(meta.Name, a),
		}
		if meta.Name == toolReplace {
			def.DefaultPolicy = tools.PolicyGate
			def.GateHooks = tools.GateHooks{GatePrepare: a.prepareReplace}
		}
		r.Register(def)
	}
}

func driveAgentHandler(name string, a *App) tools.HandlerFunc {
	switch name {
	case toolList:
		return handleList(a)
	case toolDownload:
		return handleDownload(a)
	case toolReplace:
		return handleReplace(a)
	default:
		return func(_ *tools.ExecContext, _ json.RawMessage) (string, error) {
			return "", fmt.Errorf("unknown google drive tool: %s", name)
		}
	}
}

func handleList(a *App) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		var in ListInput
		if len(input) > 0 {
			if err := json.Unmarshal(input, &in); err != nil {
				return "", fmt.Errorf("parsing input: %w", err)
			}
		}
		out, err := a.ListFolder(ec.Ctx, ec.Caller(), in)
		if err != nil {
			return "Error: " + err.Error(), nil
		}
		return out, nil
	}
}

func handleDownload(a *App) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		var in struct {
			FileID   string `json:"file_id"`
			ExportAs string `json:"export_as"`
			SaveTo   string `json:"save_to"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return "", fmt.Errorf("parsing input: %w", err)
		}
		if in.SaveTo == "" {
			return "Error: save_to is required: drive_download writes the file into your sandbox workspace and never returns its bytes.", nil
		}
		d, err := a.FetchFile(ec.Ctx, ec.Caller(), in.FileID, in.ExportAs)
		if err != nil {
			return "Error: " + err.Error(), nil
		}
		summary, err := tools.SaveResult(ec, in.SaveTo, d.Data, "")
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s (%s, %s). %s", quote(d.Name), scripts.OneLine(d.Mime, 80), d.Note, summary), nil
	}
}

// refusalMCP is what the workspace-bound tools answer on MCP.
func refusalMCP(tool string) string {
	return fmt.Sprintf("%s only works inside a Kit agent's sandbox run: over MCP there is no workspace to %s. "+
		"Use drive_list here to find files, and have a Kit agent do the transfer", tool, map[string]string{
		toolDownload: "save into",
		toolReplace:  "read the new file from",
	}[tool])
}
