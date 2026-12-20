package services

import (
	"context"
	"errors"
	"strings"

	"github.com/mrdon/kit/internal/models"
)

// ErrScriptMemoryScope is returned when a script's output is aimed at a
// memory scope it may never be written to.
var ErrScriptMemoryScope = errors.New("a script's output can't be saved to that memory scope")

// SaveScriptOutput saves what a scheduled script printed as a memory, as
// the job's owner. The text was written by a program working on data
// from outside Kit, so the rules are tighter than for a person's save,
// and they are checked here at the write, whatever the job was allowed
// to say when it was created (the owner's roles can change in between):
//
//   - it is an ordinary memory, never feedback: nothing a script prints
//     becomes a standing instruction, and a key that already names one
//     is refused rather than overwritten;
//   - tenant scope only for an admin owner, a role scope only for a role
//     the owner holds (or an admin);
//   - never an agent's own memory, or what an agent holds about a
//     person.
func (s *MemoryService) SaveScriptOutput(ctx context.Context, owner *Caller, content, scope, key string) error {
	if owner == nil || owner.AgentUser {
		return ErrForbidden
	}
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = string(models.ScopeTypeUser)
	}
	switch scope {
	case models.MemoryClassAgent, models.MemoryClassAgentUser:
		return ErrScriptMemoryScope
	case string(models.ScopeTypeTenant):
		if !owner.IsAdmin {
			return ErrForbidden
		}
	}
	// resolveScope refuses a role the owner does not hold.
	target, err := s.resolveScope(ctx, owner, scope, "", true)
	if err != nil {
		return err
	}
	if target.agentID != nil || target.subjectID != nil {
		return ErrScriptMemoryScope
	}
	_, _, err = models.SaveMemory(ctx, s.pool, models.MemoryWrite{
		TenantID: owner.TenantID, Writer: memoryViewer(owner),
		RoleID: target.roleID, ScopeUserID: target.scopeUserID,
		Content: content, Key: key, DataOnly: true,
	})
	return err
}
