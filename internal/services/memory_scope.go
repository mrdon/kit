package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
)

// memoryScope is a resolved scope: enough to filter a read or target a
// save.
type memoryScope struct {
	class       string
	roleID      *uuid.UUID
	scopeUserID *uuid.UUID
	agentID     *uuid.UUID
	subjectID   *uuid.UUID
}

// filter narrows a read to this scope. The agent id only matters for a
// person, who named the agent; the SQL ignores it for an agent caller.
func (m memoryScope) filter() models.MemoryFilter {
	return models.MemoryFilter{Class: m.class, RoleID: m.roleID, AgentID: m.agentID}
}

// memoryViewer says who is asking, for the SQL boundary.
func memoryViewer(c *Caller) models.MemoryViewer {
	v := models.MemoryViewer{
		TenantID: c.TenantID,
		UserID:   c.UserID,
		RoleIDs:  c.RoleIDs,
		Agent:    c.AgentUser,
		Admin:    c.IsAdmin && !c.AgentUser,
	}
	if c.AgentUser {
		v.SubjectID = c.SubjectUserID
	}
	return v
}

// resolveScope turns the scope and agent a tool call named into a
// memoryScope, refusing what this caller may not address. forWrite also
// applies the rules that only bind a save.
func (s *MemoryService) resolveScope(ctx context.Context, c *Caller, scope, agentName string, forWrite bool) (memoryScope, error) {
	scope, agentName = strings.TrimSpace(scope), strings.TrimSpace(agentName)
	if c.AgentUser && agentName != "" {
		return memoryScope{}, ErrMemoryOtherAgent
	}
	if forWrite && c.AgentUser && c.SubjectUserID != nil && scope != models.MemoryClassAgentUser {
		return memoryScope{}, ErrSubjectRunMemory
	}
	switch scope {
	case string(models.ScopeTypeUser):
		if c.AgentUser {
			return s.agentScope(ctx, c, "", models.MemoryClassAgent)
		}
		if c.UserID == uuid.Nil {
			return memoryScope{}, ErrMemoryNoUser
		}
		return memoryScope{class: models.MemoryClassUser, scopeUserID: &c.UserID}, nil
	case string(models.ScopeTypeTenant):
		// Tenant memory is read into everyone's context, so one agent
		// could steer every other agent and assistant with it.
		if forWrite && c.AgentUser {
			return memoryScope{}, ErrAgentTenantMemory
		}
		return memoryScope{class: models.MemoryClassTenant}, nil
	case models.MemoryClassAgent, models.MemoryClassAgentUser:
		if !forWrite && !c.AgentUser && scope == models.MemoryClassAgentUser && agentName == "" {
			// "What do agents remember about me?", across all of them.
			if c.UserID == uuid.Nil {
				return memoryScope{}, ErrMemoryNoUser
			}
			return memoryScope{class: scope, subjectID: &c.UserID}, nil
		}
		return s.agentScope(ctx, c, agentName, scope)
	}
	if forWrite && c.AgentUser && scope == models.RoleMember {
		return memoryScope{}, ErrAgentMemberMemory
	}
	if forWrite && !c.IsAdmin && !hasRole(c, scope) {
		return memoryScope{}, ErrForbidden
	}
	rid, err := ResolveRoleID(ctx, s.pool, c.TenantID, scope)
	if err != nil {
		return memoryScope{}, err
	}
	return memoryScope{class: models.MemoryClassRole, roleID: &rid}, nil
}

// agentScope resolves the two agent-held scopes. An agent addresses its
// own (and its run's subject); a person names the agent, and is either an
// admin working on the agent's own memory or anyone working on what the
// agent holds about themselves.
func (s *MemoryService) agentScope(ctx context.Context, c *Caller, agentName, class string) (memoryScope, error) {
	if c.UserID == uuid.Nil {
		return memoryScope{}, ErrMemoryNoUser
	}
	out := memoryScope{class: class}
	if c.AgentUser {
		out.scopeUserID, out.agentID = &c.UserID, &c.UserID
		if class == models.MemoryClassAgentUser {
			if c.SubjectUserID == nil {
				return memoryScope{}, ErrMemoryNoSubject
			}
			out.subjectID = c.SubjectUserID
		}
		return out, nil
	}
	if class == models.MemoryClassAgent && !c.IsAdmin {
		return memoryScope{}, ErrMemoryAgentAdmin
	}
	if agentName == "" {
		return memoryScope{}, ErrMemoryNeedsAgent
	}
	agentID, err := models.FindAgentUserID(ctx, s.pool, c.TenantID, agentName)
	if err != nil {
		return memoryScope{}, err
	}
	if agentID == uuid.Nil {
		return memoryScope{}, fmt.Errorf("no agent named %q: %w", agentName, ErrNotFound)
	}
	out.scopeUserID, out.agentID = &agentID, &agentID
	if class == models.MemoryClassAgentUser {
		out.subjectID = &c.UserID
	}
	return out, nil
}

// NewMemoryService returns a MemoryService for code outside the tool
// surfaces that saves a memory on a person's behalf, as that person.
func NewMemoryService(pool *pgxpool.Pool) *MemoryService {
	return &MemoryService{pool: pool}
}
