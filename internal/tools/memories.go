package tools

import (
	"encoding/json"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/services"
)

func registerMemoryTools(r *Registry, isAdmin bool) {
	for _, meta := range services.MemoryTools {
		if meta.AdminOnly && !isAdmin {
			continue
		}
		r.Register(Def{
			Name:        meta.Name,
			Description: meta.Description,
			Schema:      meta.Schema,
			AdminOnly:   meta.AdminOnly,
			Handler:     memoryHandler(meta.Name),
		})
	}
}

// memoryHandler is the agent-loop side of a memory tool: parse, hand to
// the shared service runner, return its text. internal/mcp/memories.go is
// the other side and does the same.
func memoryHandler(name string) HandlerFunc {
	return func(ec *ExecContext, input json.RawMessage) (string, error) {
		args, err := services.ParseMemoryToolArgs(input)
		if err != nil {
			return "", err
		}
		sessionID := uuid.Nil
		if ec.Session != nil {
			sessionID = ec.Session.ID
		}
		return ec.Svc.Memories.RunMemoryTool(ec.Ctx, ec.Caller(), name, args, sessionID)
	}
}
