package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// registerAgentTools puts the agents tools on the agent-loop registry.
// Admins get the management tools. finish_task_run is registered only for
// a caller that is itself an agent: nobody else has a run to finish from
// inside the loop. handoff is the other way round: it is for people, and
// only for a person who has an agent to hand work to, whose names its
// description then lists.
func registerAgentTools(ctx context.Context, r *tools.Registry, caller *services.Caller, isAdmin bool, svc *AgentService) {
	for _, meta := range agentTools {
		if meta.AdminOnly && !isAdmin {
			continue
		}
		isFinish := meta.Name == toolFinishTaskRun
		if isFinish && (caller == nil || !caller.AgentUser) {
			continue
		}
		if isTriggerTool(meta.Name) && caller != nil && caller.AgentUser {
			continue // an agent does not wire its own triggers
		}
		if readsRuns(meta.Name) && caller != nil && caller.AgentUser {
			continue // an agent does not read runs, its own or anyone's
		}
		description := meta.Description
		if meta.Name == toolHandoff {
			roster := handoffRoster(ctx, caller, svc)
			if len(roster) == 0 {
				continue
			}
			description = handoffDescription(description, roster)
		}
		r.Register(tools.Def{
			Name:        meta.Name,
			Description: description,
			Schema:      meta.Schema,
			AdminOnly:   meta.AdminOnly,
			// Ending your own run is not something to ask approval for.
			DenyCallerGate: isFinish,
			Handler:        agentToolHandler(meta.Name, svc),
		})
	}
}

// handoffRoster is who a caller in Kit's own loop may hand work to. Empty
// for an agent, which hands on with finish_task_run, and when the lookup
// fails: the tool is then left out rather than offered with nobody in it.
func handoffRoster(ctx context.Context, caller *services.Caller, svc *AgentService) []services.AgentRosterEntry {
	if caller == nil || caller.AgentUser {
		return nil
	}
	roster, err := svc.Roster(ctx, caller)
	if err != nil {
		slog.Warn("listing agents for the handoff tool", "tenant_id", caller.TenantID, "error", err)
		return nil
	}
	return roster
}

func agentToolHandler(name string, svc *AgentService) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		args := toolArgs{}
		if len(input) > 0 {
			if err := json.Unmarshal(input, &args); err != nil {
				return "", fmt.Errorf("parsing input: %w", err)
			}
		}
		ctx := WithChangeSource(ec.Ctx, SourceKit)
		if name == toolHandoff {
			// Where the person asked, so the agent can answer there.
			channel, thread, message := task.OriginThread(ec)
			ctx = withOrigin(ctx, slackOrigin{Channel: channel, ThreadTS: thread, MessageTS: message})
		}
		out, err := svc.callTool(ctx, ec.Caller(), name, args, ec.TaskID)
		if err != nil {
			return "", errors.New(toolError(err))
		}
		return out, nil
	}
}
