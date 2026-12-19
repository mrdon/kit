package sandbox

import (
	"encoding/json"
	"fmt"

	"github.com/mrdon/kit/internal/tools"
)

func registerAgentTools(r *tools.Registry, s *Service) {
	for _, meta := range runnerTools {
		r.Register(tools.Def{
			Name:        meta.Name,
			Description: meta.Description,
			Schema:      meta.Schema,
			AdminOnly:   meta.AdminOnly,
			Handler:     agentHandler(meta.Name, s),
		})
	}
}

func agentHandler(name string, s *Service) tools.HandlerFunc {
	return func(ec *tools.ExecContext, raw json.RawMessage) (string, error) {
		switch name {
		case "create_runner_registration_token":
			return s.toolCreateToken(ec.Ctx, ec.Caller(), raw)
		case "list_runners":
			return s.toolList(ec.Ctx, ec.Caller())
		case "revoke_runner":
			return s.toolRevoke(ec.Ctx, ec.Caller(), raw)
		default:
			return "", fmt.Errorf("unknown runner tool: %s", name)
		}
	}
}
