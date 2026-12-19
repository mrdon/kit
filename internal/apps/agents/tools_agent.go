package agents

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// registerAgentTools puts the agents tools on the agent-loop registry.
// Admins get the management tools. finish_task_run is registered only for
// a caller that is itself an agent: nobody else has a run to finish from
// inside the loop.
func registerAgentTools(r *tools.Registry, caller *services.Caller, isAdmin bool, svc *AgentService) {
	for _, meta := range agentTools {
		if meta.AdminOnly && !isAdmin {
			continue
		}
		isFinish := meta.Name == toolFinishTaskRun
		if isFinish && (caller == nil || !caller.AgentUser) {
			continue
		}
		r.Register(tools.Def{
			Name:        meta.Name,
			Description: meta.Description,
			Schema:      meta.Schema,
			AdminOnly:   meta.AdminOnly,
			// Ending your own run is not something to ask approval for.
			DenyCallerGate: isFinish,
			Handler:        agentToolHandler(meta.Name, svc),
		})
	}
}

func agentToolHandler(name string, svc *AgentService) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		args := toolArgs{}
		if len(input) > 0 {
			if err := json.Unmarshal(input, &args); err != nil {
				return "", fmt.Errorf("parsing input: %w", err)
			}
		}
		out, err := svc.callTool(ec.Ctx, ec.Caller(), name, args, ec.TaskID)
		if err != nil {
			return "", errors.New(toolError(err))
		}
		return out, nil
	}
}
