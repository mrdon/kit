package tools

import (
	"encoding/json"
	"fmt"

	"github.com/mrdon/kit/internal/services"
)

// registerFileTools puts the kept-file tools on the agent registry. Who
// may read or write what is decided in services.FileService, not here.
func registerFileTools(r *Registry) {
	for _, meta := range services.FileTools {
		r.Register(Def{
			Name:        meta.Name,
			Description: meta.Description,
			Schema:      meta.Schema,
			Handler:     fileHandler(meta.Name),
		})
	}
}

// registerPurgeFileTool adds purge_kept_file for admins. It is gated: a
// call makes a decision card, and the handler runs only once a person has
// approved it. The handler is the one way to services.FileService.Purge,
// which refuses any context without the approval token.
func registerPurgeFileTool(r *Registry, isAdmin bool) {
	if !isAdmin {
		return
	}
	meta := services.PurgeFileTool
	r.Register(Def{
		Name:          meta.Name,
		Description:   meta.Description,
		Schema:        meta.Schema,
		AdminOnly:     true,
		DefaultPolicy: PolicyGate,
		GateCardPreview: func(_ *ExecContext, input json.RawMessage) GateCardPreview {
			return GateCardPreview{Title: "Purge a kept file for good?"}
		},
		// Preparing its own card marks the tool as one that only its
		// own card may approve (Registry.OwnCardTools).
		GateHooks: GateHooks{GatePrepare: func(_ *ExecContext, _ json.RawMessage) (GatePlan, error) {
			return GatePlan{Preview: GateCardPreview{Title: "Purge a kept file for good?"}}, nil
		}},
		Handler: func(ec *ExecContext, input json.RawMessage) (string, error) {
			args := map[string]any{}
			if len(input) > 0 {
				if err := json.Unmarshal(input, &args); err != nil {
					return "", fmt.Errorf("parsing input: %w", err)
				}
			}
			files := ec.Svc.Files
			return files.PurgeToolCall(ec.Ctx, files.ActorFor(ec.Ctx, ec.Caller(), ec.TaskID), args)
		},
	})
}

func fileHandler(name string) HandlerFunc {
	return func(ec *ExecContext, input json.RawMessage) (string, error) {
		args := map[string]any{}
		if len(input) > 0 {
			if err := json.Unmarshal(input, &args); err != nil {
				return "", fmt.Errorf("parsing input: %w", err)
			}
		}
		files := ec.Svc.Files
		caller := ec.Caller()
		// ec.TaskID is the job this run executes: for a named agent it
		// leads to the run, and so to the run's subject user.
		return files.FileToolCall(ec.Ctx, files.ActorFor(ec.Ctx, caller, ec.TaskID), name, args)
	}
}
