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
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/delegations"
	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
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

// grantDelegationGatePrepare is the card a chat call to grant_delegation
// files: a grant never happens on the model's say alone, because anything
// that reaches the model (a message, a fetched page, an email) could talk it
// into opening a mailbox. The card is the person's own, and the grant is
// made when they approve it. Only the settings page grants directly.
func grantDelegationGatePrepare(ec *tools.ExecContext, input json.RawMessage) (tools.GatePlan, error) {
	c := ec.Caller()
	if c.UserID == uuid.Nil || c.AgentUser || !c.IsUser() {
		return tools.GatePlan{}, &tools.GateRefused{Reason: delegations.ErrPeopleOnly.Error() + "."}
	}
	var inp struct {
		Agent      string `json:"agent"`
		Permission string `json:"permission"`
	}
	if err := json.Unmarshal(input, &inp); err != nil {
		return tools.GatePlan{}, &tools.GateRefused{Reason: "Say which agent and which permission."}
	}
	return tools.GatePlan{Preview: GrantCardPreview(c.UserID, inp.Agent, inp.Permission)}, nil
}

// GrantCardPreview is the card text for a grant request, scoped to the
// person alone. Both surfaces use it, so the card reads the same however it
// was asked for. The names are the model's words: quoted.
func GrantCardPreview(user uuid.UUID, agent, perm string) tools.GateCardPreview {
	what := delegations.Permissions[strings.TrimSpace(perm)]
	if what == "" {
		what = "act on your data"
	}
	return tools.GateCardPreview{
		Title: "Let " + strconv.Quote(email.CleanLine(agent)) + " " + what + "?",
		Body: "Kit was asked to give this agent a permission over your own data (" + strconv.Quote(email.CleanLine(perm)) + "). " +
			"Approve only if you asked for this. You can take it back at any time in Tasks settings.",
		GateScopes:   tools.GateScopes{UserScopes: []uuid.UUID{user}},
		ApproveLabel: "Allow", SkipLabel: "Don't allow",
	}
}

func delegationAgentHandler(svc *TaskService, tool string) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		if tool == toolGrantDelegation {
			if _, _, ok := approval.FromCtx(ec.Ctx); !ok {
				return "", errors.New("grant_delegation needs the person's approval on a card")
			}
		}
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
		if tool == toolGrantDelegation {
			// The MCP server files the approval card itself (it never gets here).
			return mcp.NewToolResultError("grant_delegation needs the person's approval on a card."), nil
		}
		text, refused, err := delegationToolText(ctx, svc, caller, tool, req.GetString("agent", ""), req.GetString("permission", ""))
		return mcpText(text, refused, err)
	})
}
