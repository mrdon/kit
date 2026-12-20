package agents

// Built-in agents: the ones Kit can set up in one step because the app
// that gives them work knows their charter, model and tools. Creating one
// never turns its work on; that stays a separate, explicit step.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/services"
)

const toolAddBuiltin = "add_builtin_agent"

func init() {
	agentTools = append(agentTools, services.ToolMeta{
		Name: toolAddBuiltin,
		Description: "Set up one of Kit's built-in agents in one step: it is created with its charter, model and tools already in place. " +
			"Call with no kind to see which there are. Creating one does not start it working: the reply says how to turn that on, and how to turn it off again.",
		Schema: services.Props(map[string]any{
			"kind": services.Field("string", "Which built-in agent, e.g. \"copywriter\" or \"inbox_triage\". Leave out to list them."),
			"name": services.Field("string", "Optional display name, if the default is taken or you want another."),
			"roles": map[string]any{
				"type": "array", "items": map[string]any{"type": "string"},
				"description": "Roles (teams) whose tasks it works. Needed for an agent that is handed tasks; the listing says which.",
			},
			"home_channel": services.Field("string", "Optional Slack channel ID it may post in."),
		}),
		AdminOnly: true,
	})
}

// AddBuiltinInput is one add_builtin_agent call.
type AddBuiltinInput struct {
	Kind        string
	Name        string
	Roles       []string
	HomeChannel string
}

// AddBuiltin creates a built-in agent with its charter, model, grants and
// roles. Admin only. If a later step fails the agent is removed again, so
// a failed call does not leave a half-made agent behind.
func (s *AgentService) AddBuiltin(ctx context.Context, c *services.Caller, in AddBuiltinInput) (*AgentDetail, agenthooks.Builtin, error) {
	if err := requireAdmin(c); err != nil {
		return nil, agenthooks.Builtin{}, err
	}
	b, ok := agenthooks.BuiltinByKind(strings.ToLower(strings.TrimSpace(in.Kind)))
	if !ok {
		return nil, b, fmt.Errorf("there is no built-in agent %q. The ones there are:\n%s", in.Kind, builtinsText())
	}
	if b.NeedsRole && len(in.Roles) == 0 {
		return nil, b, fmt.Errorf("%s works tasks owned by a team: pass roles, the role or roles whose tasks it should take", b.Name)
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = b.Name
	}
	d, err := s.CreateConfigured(ctx, c,
		CreateInput{Name: name, Description: b.Charter, Model: b.Model, HomeChannel: in.HomeChannel, MaxTurnsPerRun: b.MaxTurnsPerRun},
		in.Roles, b.Tools)
	if err != nil {
		return nil, b, err
	}
	// Which built-in it is, so the console can show that built-in's switch.
	if _, err := s.pool.Exec(ctx, `UPDATE agent_profiles SET builtin_kind = $3 WHERE tenant_id = $1 AND user_id = $2`,
		c.TenantID, d.UserID, b.Kind); err != nil {
		cause := fmt.Errorf("marking the agent as built-in: %w", err)
		if _, derr := s.Delete(ctx, c, d.UserID.String()); derr != nil {
			return nil, b, errors.Join(cause, fmt.Errorf("removing the half-made agent: %w", derr))
		}
		return nil, b, cause
	}
	d.BuiltinKind = b.Kind
	return d, b, nil
}

func (s *AgentService) toolAddBuiltin(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	if err := requireAdmin(c); err != nil {
		return "", err
	}
	if strings.TrimSpace(args.str("kind")) == "" {
		return "Built-in agents:\n" + builtinsText(), nil
	}
	roles, _ := args.strings("roles")
	d, b, err := s.AddBuiltin(ctx, c, AddBuiltinInput{
		Kind: args.str("kind"), Name: args.str("name"), Roles: roles, HomeChannel: args.str("home_channel"),
	})
	if err != nil {
		return "", err
	}
	out := "Created " + d.Name + ". It is not doing anything yet.\n\n" + services.FormatAgentDetail(agentView(d))
	if b.NextStep != "" {
		out += "\n\nNext: " + strings.ReplaceAll(b.NextStep, "{agent}", d.Name)
	}
	return out, nil
}

// builtinsText lists the built-in kinds for the tool's replies.
func builtinsText() string {
	var sb strings.Builder
	for _, b := range agenthooks.Builtins() {
		fmt.Fprintf(&sb, "- %s: %s", b.Kind, b.Summary)
		if b.NeedsRole {
			sb.WriteString(" Needs roles.")
		}
		sb.WriteString("\n")
	}
	if sb.Len() == 0 {
		return "(none)"
	}
	return strings.TrimRight(sb.String(), "\n")
}

// taskOfJob is agenthooks.TaskOfJob: the task the run carried by a job is
// working, when it has one.
func (s *AgentService) taskOfJob(ctx context.Context, tenantID, jobID uuid.UUID) (uuid.UUID, bool, error) {
	run, err := getRunByJob(ctx, s.pool, tenantID, jobID)
	if err != nil {
		return uuid.Nil, false, err
	}
	if run == nil || run.TaskID == nil {
		return uuid.Nil, false, nil
	}
	return *run.TaskID, true, nil
}
