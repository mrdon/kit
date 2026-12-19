package models

// Who may read and change which memory. Every rule here is a SQL
// predicate over memories (m) joined to its scopes row (sc), so a tool
// handed a hostile id or name gets "not found", never a row it then has to
// remember to refuse. The prompt is not part of the boundary.
//
// The five places a memory can live:
//
//	tenant        sc has no role and no user; m.agent_user_id IS NULL
//	role          sc.role_id set;             m.agent_user_id IS NULL
//	user          sc.user_id = a person;      m.agent_user_id IS NULL
//	agent         sc.user_id = the agent;     m.subject_user_id IS NULL
//	agent + user  sc.user_id = the agent;     m.subject_user_id = the person
//
// Agent memory hangs off the agent's own user scope row on purpose: a
// query written before these columns existed filters on sc.user_id and
// still shows it to nobody but the agent.

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// MemoryViewer is who is asking.
type MemoryViewer struct {
	TenantID uuid.UUID
	// UserID is the person, or the named agent when Agent is set. uuid.Nil
	// (a device, the website widget) sees tenant and role memory only.
	UserID  uuid.UUID
	RoleIDs []uuid.UUID
	// Agent marks UserID as a named agent in a run.
	Agent bool
	// SubjectID is the run's subject user, if it has one. Only an agent
	// has a subject.
	SubjectID *uuid.UUID
	// Admin is a human admin. It widens nothing by default; see
	// MemoryFilter.AgentID and modifySQL.
	Admin bool
}

// Memory scope classes a filter can narrow to.
const (
	MemoryClassTenant    = "tenant"
	MemoryClassRole      = "role"
	MemoryClassUser      = "user"
	MemoryClassAgent     = "agent"
	MemoryClassAgentUser = "agent_user"
)

// MemoryFilter narrows what a viewer may read. It can only take away,
// with one exception spelled out on AgentID.
type MemoryFilter struct {
	// Class keeps one scope class; empty keeps them all.
	Class string
	// RoleID, with MemoryClassRole, keeps that role's memories.
	RoleID *uuid.UUID
	// AgentID is the agent a person named. With MemoryClassAgentUser it
	// keeps that agent's memories about the viewer. With MemoryClassAgent
	// it is the one widening: an admin reads that agent's own memories,
	// which are otherwise visible only to the agent. A non-admin gets
	// nothing.
	AgentID *uuid.UUID
	// AdminAgentScopes lets an admin's lookup by id reach any agent's own
	// memories (never agent + user ones about somebody else).
	AdminAgentScopes bool
	// Kind keeps one kind; empty keeps them all.
	Kind string
	// ExcludeFeedback drops standing instructions (they are listed apart).
	ExcludeFeedback bool
	// ExcludeAgentOwned drops every memory an agent holds, including the
	// ones about the viewer.
	ExcludeAgentOwned bool
}

// memArgs numbers bind parameters as clauses are built.
type memArgs struct{ vals []any }

func (a *memArgs) add(v any) string {
	a.vals = append(a.vals, v)
	return fmt.Sprintf("$%d", len(a.vals))
}

const (
	memUnowned  = "m.agent_user_id IS NULL"
	memIsTenant = "sc.role_id IS NULL AND sc.user_id IS NULL"
	memNothing  = "false"
)

// readSQL is everything v may read with no filter.
func (v MemoryViewer) readSQL(a *memArgs) string {
	clauses := []string{"(" + memIsTenant + " AND " + memUnowned + ")"}
	if len(v.RoleIDs) > 0 {
		clauses = append(clauses, "(sc.role_id = ANY("+a.add(v.RoleIDs)+") AND "+memUnowned+")")
	}
	if v.UserID == uuid.Nil {
		return strings.Join(clauses, " OR ")
	}
	me := a.add(v.UserID)
	if v.Agent {
		// Its own memory in any run; memory about a person only in a
		// run whose subject is that person.
		clauses = append(clauses, "(sc.user_id = "+me+" AND m.subject_user_id IS NULL)")
		if v.SubjectID != nil {
			clauses = append(clauses, "(sc.user_id = "+me+" AND m.agent_user_id = "+me+
				" AND m.subject_user_id = "+a.add(*v.SubjectID)+")")
		}
		return strings.Join(clauses, " OR ")
	}
	clauses = append(clauses,
		"(sc.user_id = "+me+" AND "+memUnowned+")",
		// What any agent holds about this person is theirs to see.
		"(m.subject_user_id = "+me+")")
	return strings.Join(clauses, " OR ")
}

// visibleSQL is readSQL narrowed by f.
func (v MemoryViewer) visibleSQL(f MemoryFilter, a *memArgs) string {
	human := !v.Agent
	var base string
	switch {
	case human && f.Class == MemoryClassAgent:
		if !v.Admin || f.AgentID == nil {
			return memNothing
		}
		base = "m.agent_user_id = " + a.add(*f.AgentID) + " AND m.subject_user_id IS NULL"
	case human && v.Admin && f.AdminAgentScopes:
		base = v.readSQL(a) + " OR (m.agent_user_id IS NOT NULL AND m.subject_user_id IS NULL)"
	default:
		base = v.readSQL(a)
	}
	narrow := []string{"(" + base + ")"}
	switch f.Class {
	case "", MemoryClassAgent:
		if v.Agent && f.Class == MemoryClassAgent {
			narrow = append(narrow, "sc.user_id IS NOT NULL AND m.subject_user_id IS NULL")
		}
	case MemoryClassTenant:
		narrow = append(narrow, memIsTenant)
	case MemoryClassRole:
		if f.RoleID == nil {
			return memNothing
		}
		narrow = append(narrow, "sc.role_id = "+a.add(*f.RoleID))
	case MemoryClassUser:
		// An agent's "user" scope is its own memory.
		if v.Agent {
			narrow = append(narrow, "sc.user_id IS NOT NULL AND m.subject_user_id IS NULL")
		} else {
			narrow = append(narrow, "sc.user_id IS NOT NULL AND "+memUnowned)
		}
	case MemoryClassAgentUser:
		narrow = append(narrow, "m.subject_user_id IS NOT NULL")
		if human && f.AgentID != nil {
			narrow = append(narrow, "m.agent_user_id = "+a.add(*f.AgentID))
		}
	default:
		return memNothing
	}
	return strings.Join(append(narrow, f.restSQL(a)...), " AND ")
}

// restSQL is the part of a filter that is not about scope.
func (f MemoryFilter) restSQL(a *memArgs) []string {
	var out []string
	switch f.Kind {
	case "":
	case MemoryKindFact:
		out = append(out, "(m.kind IS NULL OR m.kind = 'fact')")
	default:
		out = append(out, "m.kind = "+a.add(f.Kind))
	}
	if f.ExcludeFeedback {
		out = append(out, "(m.kind IS NULL OR m.kind <> 'feedback')")
	}
	if f.ExcludeAgentOwned {
		out = append(out, memUnowned)
	}
	return out
}

// modifySQL is what v may edit or forget.
//
//   - An agent: what it could have written. Its own memory, its memory
//     about the current run's subject, and the memory of roles it holds.
//     Never tenant memory.
//   - A person: their own, and whatever an agent holds about them.
//   - An admin: also anything that is not about one particular person
//     (tenant, role, anyone's personal memory as before, an agent's own).
//     Not an agent's memory about somebody else.
func (v MemoryViewer) modifySQL(a *memArgs) string {
	if v.UserID == uuid.Nil {
		return memNothing
	}
	me := a.add(v.UserID)
	if v.Agent {
		clauses := []string{"(sc.user_id = " + me + " AND m.subject_user_id IS NULL)"}
		if len(v.RoleIDs) > 0 {
			clauses = append(clauses, "(sc.role_id = ANY("+a.add(v.RoleIDs)+") AND "+memUnowned+")")
		}
		if v.SubjectID != nil {
			clauses = append(clauses, "(sc.user_id = "+me+" AND m.agent_user_id = "+me+
				" AND m.subject_user_id = "+a.add(*v.SubjectID)+")")
		}
		return strings.Join(clauses, " OR ")
	}
	clauses := []string{"(m.subject_user_id = " + me + ")"}
	if v.Admin {
		clauses = append(clauses, "(m.subject_user_id IS NULL)")
	} else {
		clauses = append(clauses, "(sc.user_id = "+me+" AND "+memUnowned+")")
	}
	return strings.Join(clauses, " OR ")
}
