package agents

// The trigger tools, on both surfaces through callTool: list the kinds,
// make and change bindings, and a person's own opt-in.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/services"
)

const (
	toolListTriggerKinds = "list_trigger_kinds"
	toolCreateBinding    = "create_trigger_binding"
	toolUpdateBinding    = "update_trigger_binding"
	toolDeleteBinding    = "delete_trigger_binding"
	toolListBindings     = "list_trigger_bindings"
	toolSetOptin         = "set_trigger_optin"
)

var triggerToolNames = []string{
	toolListTriggerKinds, toolCreateBinding, toolUpdateBinding, toolDeleteBinding, toolListBindings, toolSetOptin,
}

func init() { agentTools = append(agentTools, triggerTools...) }

const bindingIDDesc = "The binding's UUID, from list_trigger_bindings."

var triggerTools = []services.ToolMeta{
	{
		Name: toolListTriggerKinds,
		Description: "List the kinds of trigger an agent can be connected to: something outside the tasks that decides there is work " +
			"(new mail, a promo coming due) and opens a task for the agent. Shows each kind's settings and whether it reads untrusted " +
			"input, puts a person on its tasks, or reads a person's own data (and so needs each person to opt in).",
		Schema: services.Props(map[string]any{}),
	},
	{
		Name: toolCreateBinding,
		Description: "Connect a trigger kind to an agent. The tasks it opens go to the agent in the role you name, which the agent must work in. " +
			"A kind that reads input anyone can write (mail) can't be connected to an agent that holds a tool that leaves Kit. " +
			"Admins, and members of that role, can do this. For a kind that reads a person's own data, each person then opts in with set_trigger_optin.",
		Schema: services.PropsReq(map[string]any{
			"kind":     services.Field("string", "The kind's name, from list_trigger_kinds."),
			"agent":    services.Field("string", agentRefDesc),
			"role":     services.Field("string", "The role that owns the tasks it opens."),
			"settings": map[string]any{"type": "object", "description": "The kind's settings, per its schema in list_trigger_kinds. Omit if it has none."},
			"enabled":  services.Field("boolean", "false makes it switched off (default true)."),
		}, "kind", "agent", "role"),
	},
	{
		Name:        toolUpdateBinding,
		Description: "Change a trigger binding: its agent, role, settings, or switch it off and on (enabled). Only the fields you pass change.",
		Schema: services.PropsReq(map[string]any{
			"binding_id": services.Field("string", bindingIDDesc),
			"agent":      services.Field("string", agentRefDesc),
			"role":       services.Field("string", "New role that owns the tasks it opens."),
			"settings":   map[string]any{"type": "object", "description": "New settings. Replaces the old ones."},
			"enabled":    services.Field("boolean", "false stops it opening tasks; true resumes it."),
		}, "binding_id"),
	},
	{
		Name:        toolDeleteBinding,
		Description: "Delete a trigger binding. Tasks it already opened are kept.",
		Schema: services.PropsReq(map[string]any{
			"binding_id": services.Field("string", bindingIDDesc),
		}, "binding_id"),
	},
	{
		Name: toolListBindings,
		Description: "List trigger bindings: kind, agent, role, whether on, and what the last poll said (ok, refused with why, or error). " +
			"Admins see all; others see their roles' bindings and every one that reads a person's own data, with whether you have opted in.",
		Schema: services.Props(map[string]any{
			"kind":  services.Field("string", "Only this kind."),
			"agent": services.Field("string", "Only this agent (name or UUID)."),
		}),
	},
	{
		Name: toolSetOptin,
		Description: "Opt yourself in or out of a trigger binding that reads a person's own data (your mail, say). " +
			"It does nothing for you until you opt in, and only you can set it for yourself.",
		Schema: services.PropsReq(map[string]any{
			"binding_id": services.Field("string", bindingIDDesc),
			"enabled":    services.Field("boolean", "true opts you in, false opts you out."),
		}, "binding_id", "enabled"),
	},
}

func isTriggerTool(name string) bool { return slices.Contains(triggerToolNames, name) }

// triggerTool runs the trigger tools for both surfaces.
func (s *AgentService) triggerTool(ctx context.Context, c *services.Caller, name string, args toolArgs) (string, error) {
	if c == nil || c.AgentUser {
		return "", ErrBindingForbidden
	}
	switch name {
	case toolListTriggerKinds:
		return formatKinds(agenthooks.TriggerKinds()), nil
	case toolListBindings:
		vs, err := s.ListBindings(ctx, c, args.str("kind"), args.str("agent"))
		if err != nil {
			return "", err
		}
		return formatBindings(vs), nil
	case toolCreateBinding:
		settings, err := args.object("settings")
		if err != nil {
			return "", err
		}
		agent, role := args.str("agent"), args.str("role")
		b, err := s.CreateBinding(ctx, c, BindingInput{
			Kind: args.str("kind"), Agent: &agent, Role: &role, Settings: settings, Enabled: args.boolPtr("enabled"),
		})
		if err != nil {
			return "", err
		}
		return "Connected.\n\n" + s.bindingText(ctx, c, b), nil
	}
	return s.bindingEditTool(ctx, c, name, args)
}

func (s *AgentService) bindingEditTool(ctx context.Context, c *services.Caller, name string, args toolArgs) (string, error) {
	id, err := uuid.Parse(args.str("binding_id"))
	if err != nil {
		return "", errors.New("binding_id must be a UUID (see list_trigger_bindings)")
	}
	switch name {
	case toolDeleteBinding:
		if err := s.DeleteBinding(ctx, c, id); err != nil {
			return "", err
		}
		return "Trigger binding deleted. Tasks it opened are kept.", nil
	case toolSetOptin:
		on := args.boolean("enabled")
		b, err := s.SetOptin(ctx, c, id, on)
		if err != nil {
			return "", err
		}
		if on {
			return fmt.Sprintf("You are opted in to %s.", b.Kind), nil
		}
		return fmt.Sprintf("You are opted out of %s.", b.Kind), nil
	}
	settings, err := args.object("settings")
	if err != nil {
		return "", err
	}
	b, err := s.UpdateBinding(ctx, c, id, BindingInput{
		Agent: args.strPtr("agent"), Role: args.strPtr("role"), Settings: settings, Enabled: args.boolPtr("enabled"),
	})
	if err != nil {
		return "", err
	}
	return "Updated.\n\n" + s.bindingText(ctx, c, b), nil
}

// object reads a JSON object argument as raw JSON, or nil when absent.
func (a toolArgs) object(key string) (json.RawMessage, error) {
	v, ok := a[key]
	if !ok || v == nil {
		return nil, nil
	}
	if _, isMap := v.(map[string]any); !isMap {
		return nil, fmt.Errorf("%s must be a JSON object", key)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encoding %s: %w", key, err)
	}
	return raw, nil
}

func (s *AgentService) bindingText(ctx context.Context, c *services.Caller, b *TriggerBinding) string {
	k, _ := agenthooks.TriggerKindByName(b.Kind)
	v := BindingView{TriggerBinding: *b, Personal: k.Personal, CanEdit: true}
	s.decorate(ctx, c, &v)
	return formatBindings([]BindingView{v})
}

func formatKinds(kinds []agenthooks.TriggerKind) string {
	if len(kinds) == 0 {
		return "No trigger kinds are registered."
	}
	var b strings.Builder
	for _, k := range kinds {
		var traits []string
		if k.UntrustedInput {
			traits = append(traits, "reads untrusted input: not for an agent that holds a tool leaving Kit")
		}
		if k.SetsSubject {
			traits = append(traits, "puts a person on its tasks")
		}
		if k.Personal {
			traits = append(traits, "reads a person's own data: each person opts in")
		}
		fmt.Fprintf(&b, "- %s: %s\n", k.Name, k.Description)
		if len(traits) > 0 {
			fmt.Fprintf(&b, "    %s\n", strings.Join(traits, "; "))
		}
		if len(k.Settings) > 0 {
			fmt.Fprintf(&b, "    settings: %s\n", k.Settings)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatBindings(vs []BindingView) string {
	if len(vs) == 0 {
		return "No trigger bindings."
	}
	var b strings.Builder
	for i := range vs {
		v := &vs[i]
		state := "on"
		if !v.Enabled {
			state = "OFF"
		}
		fmt.Fprintf(&b, "- %s -> %s in %s, %s, last poll: %s [binding_id:%s]\n", v.Kind, v.AgentName, v.RoleName, state, v.Status, v.ID)
		if v.LastError != "" {
			fmt.Fprintf(&b, "    %s\n", v.LastError)
		}
		if v.CanEdit && len(v.Settings) > 2 {
			fmt.Fprintf(&b, "    settings: %s\n", v.Settings)
		}
		if v.Personal {
			fmt.Fprintf(&b, "    you are opted in: %t\n", v.OptedIn)
			if v.CanEdit {
				fmt.Fprintf(&b, "    people opted in: %d\n", v.OptedInCount)
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
