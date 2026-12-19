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
