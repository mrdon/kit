package tools

import (
	"encoding/json"
	"fmt"

	"github.com/mrdon/kit/internal/services"
)

func scriptArgs(input json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	if len(input) > 0 {
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, fmt.Errorf("parsing input: %w", err)
		}
	}
	return args, nil
}

// scriptsOf returns the script service for a call. A context built
// without services (a card resolved outside the agent loop) gets one of
// its own: the service holds no state.
func scriptsOf(ec *ExecContext) *services.ScriptService {
	if ec.Svc != nil && ec.Svc.Scripts != nil {
		return ec.Svc.Scripts
	}
	return services.NewScriptService(ec.Pool, services.NewFileService(ec.Pool))
}

func jobsOf(ec *ExecContext) *services.JobService {
	if ec.Svc != nil && ec.Svc.Jobs != nil {
		return ec.Svc.Jobs
	}
	return services.NewJobService(ec.Pool)
}

// registerScriptTools puts the library-script tools on the agent
// registry. Who may save, run or see what is decided in
// services.ScriptService, not here.
func registerScriptTools(r *Registry, caller *services.Caller) {
	for _, meta := range services.ScriptTools {
		name := meta.Name
		r.Register(Def{
			Name:        name,
			Description: meta.Description,
			Schema:      meta.Schema,
			Handler: func(ec *ExecContext, input json.RawMessage) (string, error) {
				args, err := scriptArgs(input)
				if err != nil {
					return "", err
				}
				// ec.TaskID is the job this run executes: for a named agent
				// it leads to the run, whose sandbox the script runs in.
				call := services.ScriptCall{Caller: ec.Caller(), ToolJobID: ec.TaskID}
				out, err := scriptsOf(ec).ScriptToolCall(ec.Ctx, call, name, args)
				if err != nil {
					return err.Error(), nil
				}
				return out, nil
			},
		})
	}
	// approve_script is never offered to a named agent: an agent does
	// not approve what runs. (The service refuses one regardless.)
	if caller == nil || caller.AgentUser {
		return
	}
	registerApproveScript(r)
}

// registerApproveScript adds approve_script. It is gated: a call makes
// the decision card Kit writes for that draft (GatePrepare), and the
// handler runs only once a person has approved it. The handler is the
// one way to services.ScriptService.Approve, which refuses any context
// without the approval token and any card but the one prepared here.
func registerApproveScript(r *Registry) {
	meta := services.ApproveScriptTool
	r.Register(Def{
		Name:          meta.Name,
		Description:   meta.Description,
		Schema:        meta.Schema,
		DefaultPolicy: PolicyGate,
		GatePrepare: func(ec *ExecContext, input json.RawMessage) (GatePlan, error) {
			args, err := scriptArgs(input)
			if err != nil {
				return GatePlan{}, err
			}
			plan, err := scriptsOf(ec).ApprovalToolPlan(ec.Ctx, ec.Caller(), args)
			if err != nil {
				return GatePlan{}, err
			}
			return GatePlan{
				Preview: GateCardPreview{
					Title: plan.Title, Body: plan.Body, RoleScopes: plan.RoleScopes,
					ApproveLabel: "Approve script", SkipLabel: "Don't approve",
				},
				Args: plan.Args,
				Bind: plan.Bind,
			}, nil
		},
		Handler: func(ec *ExecContext, input json.RawMessage) (string, error) {
			args, err := scriptArgs(input)
			if err != nil {
				return "", err
			}
			// A refusal is an error, so the card goes back to pending with
			// the reason instead of reading as approved.
			return scriptsOf(ec).ApproveToolCall(ec.Ctx, ec.Caller(), args)
		},
	})
}

// scriptJobCall lets create_job and update_job schedule a library
// script. handled is false for an ordinary agent job.
func scriptJobCall(ec *ExecContext, name string, input json.RawMessage) (string, bool, error) {
	args, err := scriptArgs(input)
	if err != nil {
		return "", false, err
	}
	d := services.ScriptJobDefaults{ChannelID: ec.Channel}
	if _, isCreate := args["script"]; isCreate || args["script_id"] != nil {
		d.Timezone = resolveTimezone(ec)
	}
	out, handled, err := scriptsOf(ec).ScriptJobToolCall(ec.Ctx, ec.Caller(), jobsOf(ec), name, args, d)
	if err != nil {
		return err.Error(), handled, nil
	}
	return out, handled, nil
}
