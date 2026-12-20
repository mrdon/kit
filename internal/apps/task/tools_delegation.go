package task

// The delegation tools, on both surfaces: what a person lets a named agent
// do with their own data (docs/agents.md, "Delegations"). One
// implementation (delegationToolText); the two handlers only parse and
// wrap. Only a person manages their own delegations: an agent, a device and
// an admin acting for someone else are all refused by the service. They are
// deliberately not classified with an Effect, so no agent can be granted them.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/delegations"
	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

const (
	toolListDelegations  = "list_delegations"
	toolGrantDelegation  = "grant_delegation"
	toolRevokeDelegation = "revoke_delegation"
)

func init() {
	agentField := services.Field("string", "The agent's name.")
	permField := services.Field("string", "One of: "+strings.Join(delegations.PermissionNames(), ", ")+".")
	taskTools = append(taskTools,
		services.ToolMeta{
			Name:        toolListDelegations,
			Description: "List what you have let named agents do with your own data (your mailbox). Only you can see or change it; agents cannot.",
			Schema:      services.Props(map[string]any{}),
		},
		services.ToolMeta{
			Name: toolGrantDelegation,
			Description: "Let an agent act for you on your own data: mail.read lets it read and search your mailbox, mail.send lets it send from it " +
				"(each send still needs your approval on a card). Do this only when the person asks.",
			Schema: services.PropsReq(map[string]any{"agent": agentField, "permission": permField}, "agent", "permission"),
		},
		services.ToolMeta{
			Name:        toolRevokeDelegation,
			Description: "Take a permission back from an agent. Revoking mail.send also cancels that agent's sends still waiting for your approval.",
			Schema:      services.PropsReq(map[string]any{"agent": agentField, "permission": permField}, "agent", "permission"),
		},
	)
}

// delegationToolText runs one of the three tools.
func delegationToolText(ctx context.Context, svc *TaskService, c *services.Caller, tool, agent, perm string) (string, bool, error) {
	ds := delegations.NewService(svc.pool)
	var text string
	var err error
	switch tool {
	case toolListDelegations:
		var list []delegations.Delegation
		if list, err = ds.List(ctx, c); err == nil {
			text = delegations.Format(list)
		}
	case toolGrantDelegation:
		var name string
		if name, err = ds.Grant(ctx, c, agent, perm); err == nil {
			text = fmt.Sprintf("%s may now %s (%s).", name, delegations.Permissions[strings.TrimSpace(perm)], strings.TrimSpace(perm))
		}
	case toolRevokeDelegation:
		var name string
		if name, err = ds.Revoke(ctx, c, agent, perm); err == nil {
			text = fmt.Sprintf("Took %s back from %s.", strings.TrimSpace(perm), name)
		}
	}
	if errors.Is(err, delegations.ErrPeopleOnly) || errors.Is(err, delegations.ErrNoSuchAgent) || errors.Is(err, delegations.ErrUnknownPermission) {
		return err.Error() + ".", true, nil
	}
	return text, false, err
}

func delegationAgentHandler(svc *TaskService, tool string) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		var inp struct {
			Agent      string `json:"agent"`
			Permission string `json:"permission"`
		}
		if len(input) > 0 {
			if err := json.Unmarshal(input, &inp); err != nil {
				return "", fmt.Errorf("parsing input: %w", err)
			}
		}
		text, _, err := delegationToolText(ec.Ctx, svc, ec.Caller(), tool, inp.Agent, inp.Permission)
		return text, err
	}
}

func mcpDelegation(svc *TaskService, tool string) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		text, refused, err := delegationToolText(ctx, svc, caller, tool, req.GetString("agent", ""), req.GetString("permission", ""))
		return mcpText(text, refused, err)
	})
}
