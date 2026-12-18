package invoices

import (
	"encoding/json"

	"github.com/mrdon/kit/internal/tools"
)

func registerAgentTools(r *tools.Registry, a *App) {
	for _, meta := range invoicesToolMetas() {
		name := meta.Name
		r.Register(tools.Def{
			Name:        name,
			Description: meta.Description,
			Schema:      meta.Schema,
			Handler: func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
				return a.runTool(ec.Ctx, agentInvocation(ec), name, input).Text, nil
			},
		})
	}
}

// agentInvocation reads who and where from an agent run: the person
// chatting with Kit, or for a scheduled job its owner. Either way the call
// uses that person's own invoicing connection when they have one (the
// label then only names the surface in the core's request id), else the
// asserted fallback through Kit's slack-chat or headless scheduler agent.
func agentInvocation(ec *tools.ExecContext) invocation {
	inv := invocation{Channel: ec.Channel, ThreadTS: ec.ThreadTS}
	if ec.Tenant != nil {
		inv.TenantID = ec.Tenant.ID
	}
	if ec.User != nil && ec.Device == nil && !ec.WidgetMode {
		inv.UserID = ec.User.ID
		inv.Identity.SlackUserID = ec.User.SlackUserID
	}
	inv.Identity.AgentLabel, inv.Identity.AgentKind = AgentSlackChat, KindInteractive
	if ec.TaskID != nil {
		inv.Identity.AgentLabel, inv.Identity.AgentKind = AgentScheduler, KindHeadless
	}
	switch {
	case ec.Session != nil:
		inv.Scope = SessionScope(ec.Session.ID)
	default:
		inv.Scope = "thread:" + ec.Channel + ":" + ec.ThreadTS
	}
	return inv
}
