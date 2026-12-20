package agents

// The untrusted-input guard: a trigger kind whose input anyone can write
// (mail) may not be bound to an agent that holds a tool leaving Kit,
// because text in that input could talk the agent into using it. Checked
// when a binding is made or changed, when the agent is granted a tool, at
// each poll, and when a run starts.

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/services"
)

// externalToolOf returns the first of the granted tools that leaves Kit.
func externalToolOf(granted []string) string {
	for _, name := range granted {
		if effect, ok := ToolEffect(name); ok && effect == services.EffectExternal {
			return name
		}
	}
	return ""
}

// untrustedRefusal says why an agent may not take a kind's tasks: the
// kind reads untrusted input and the agent holds an external tool.
func (s *AgentService) untrustedRefusal(ctx context.Context, tenantID, agentID uuid.UUID, kind agenthooks.TriggerKind) (string, error) {
	if !kind.UntrustedInput {
		return "", nil
	}
	granted, err := listGrantedTools(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return "", err
	}
	tool := externalToolOf(granted)
	if tool == "" {
		return "", nil
	}
	return fmt.Sprintf("%s reads input anyone can write, so it can't feed an agent that holds %s, which leaves Kit; revoke that tool first",
		kind.Name, tool), nil
}

// untrustedBindingFor returns an enabled binding of the agent whose kind
// reads untrusted input, or nil.
func (s *AgentService) untrustedBindingFor(ctx context.Context, tenantID, agentID uuid.UUID) (*TriggerBinding, error) {
	bs, err := listBindings(ctx, s.pool, tenantID, "", &agentID, true)
	if err != nil {
		return nil, err
	}
	for i := range bs {
		if k, ok := agenthooks.TriggerKindByName(bs[i].Kind); ok && k.UntrustedInput {
			return &bs[i], nil
		}
	}
	return nil, nil //nolint:nilnil // none is not an error
}

// checkGrantAgainstBindings refuses granting an external tool to an agent
// that has an enabled binding of an untrusted-input kind.
func (s *AgentService) checkGrantAgainstBindings(ctx context.Context, tenantID, agentID uuid.UUID, tool string) error {
	if effect, ok := ToolEffect(tool); !ok || effect != services.EffectExternal {
		return nil
	}
	b, err := s.untrustedBindingFor(ctx, tenantID, agentID)
	if err != nil || b == nil {
		return err
	}
	return fmt.Errorf("%s leaves Kit, and this agent has a %s trigger that reads input anyone can write; "+
		"disable or delete that trigger (binding %s) before granting it", tool, b.Kind, b.ID)
}

// untrustedAtRunStart is the last check: a run on a task that came from
// an untrusted-input kind does not start if its agent now holds an
// external tool (a grant that got round the check above, or a binding
// enabled since). It reads the flag on the task, not the binding, so
// deleting the binding does not lift it.
func (s *AgentService) untrustedAtRunStart(ctx context.Context, tenantID, agentID uuid.UUID, untrusted bool) (string, error) {
	if !untrusted {
		return "", nil
	}
	granted, err := listGrantedTools(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return "", err
	}
	tool := externalToolOf(granted)
	if tool == "" {
		return "", nil
	}
	return fmt.Sprintf("this task came from input anyone can write, so it can't be worked by an agent that holds %s, which leaves Kit; revoke that tool first", tool), nil
}
