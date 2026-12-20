package task

// A person's handoff list: the agents their mail may be routed to
// (docs/agent-tasks-and-subagents.md, section 4). Only the person edits it,
// on their settings page or over MCP, because it is their mail being
// exposed to another role. An agent can never edit any list, and the
// route_task tool reads the list of the person its run is about.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

var (
	// ErrHandoffPeopleOnly: agents, devices and the widget never edit or
	// read a handoff list.
	ErrHandoffPeopleOnly = errors.New("a handoff list belongs to a person: only they can read or change it")
	// ErrHandoffNoSuchAgent: the name matches no live agent.
	ErrHandoffNoSuchAgent = errors.New("no agent by that name")
	// ErrHandoffNotAssignable: the person could not assign a task to the
	// agent themselves, so it cannot be put on their list.
	ErrHandoffNotAssignable = errors.New("you could not assign a task to that agent yourself (it must be on, and work in a role you are in)")
)

// HandoffTarget is one agent on a person's list.
type HandoffTarget struct {
	AgentUserID uuid.UUID `json:"agent_user_id"`
	Name        string    `json:"name"`
	// Assignable is whether the person could still assign it a task
	// today. An entry that is not is kept, and refused when used.
	Assignable bool   `json:"assignable"`
	Role       string `json:"role,omitempty"`
}

// requirePerson refuses anything that is not a signed-in person.
func requirePerson(c *services.Caller) error {
	if c == nil || c.AgentUser || !c.IsUser() || c.UserID == uuid.Nil {
		return ErrHandoffPeopleOnly
	}
	return nil
}

// sharedRole is the first role (by name) in which person could assign a
// task to the agent: one the person holds and the agent works in, judged
// by the very check an assignment goes through. The implicit member role
// never counts, since nobody decided it about the agent. ok is false when
// there is none, or the user is no agent.
func (s *TaskService) sharedRole(ctx context.Context, person *services.Caller, agentID uuid.UUID) (roleID uuid.UUID, name string, ok bool, err error) {
	if OnAgentWork.CheckAssign == nil || len(person.RoleIDs) == 0 {
		return uuid.Nil, "", false, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, name FROM roles
		WHERE tenant_id = $1 AND id = ANY($2) AND name <> $3 ORDER BY name`,
		person.TenantID, person.RoleIDs, models.RoleMember)
	if err != nil {
		return uuid.Nil, "", false, fmt.Errorf("listing the person's roles: %w", err)
	}
	type roleRow struct {
		id   uuid.UUID
		name string
	}
	var mine []roleRow
	for rows.Next() {
		var r roleRow
		if err := rows.Scan(&r.id, &r.name); err != nil {
			rows.Close()
			return uuid.Nil, "", false, fmt.Errorf("reading a role: %w", err)
		}
		mine = append(mine, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return uuid.Nil, "", false, err
	}
	for _, r := range mine {
		isAgent, cerr := OnAgentWork.CheckAssign(ctx, person, func() (uuid.UUID, uuid.UUID, error) {
			return r.id, uuid.Nil, nil
		}, agentID)
		if !isAgent {
			return uuid.Nil, "", false, nil
		}
		if cerr == nil {
			return r.id, r.name, true, nil
		}
	}
	return uuid.Nil, "", false, nil
}

// resolveAgent finds a live agent by name or user id.
func (s *TaskService) resolveAgent(ctx context.Context, tenantID uuid.UUID, ref string) (uuid.UUID, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return uuid.Nil, ErrHandoffNoSuchAgent
	}
	if id, perr := uuid.Parse(ref); perr == nil {
		var ok bool
		err := s.pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM agent_profiles WHERE tenant_id = $1 AND user_id = $2 AND deleted_at IS NULL)`,
			tenantID, id).Scan(&ok)
		if err != nil {
			return uuid.Nil, fmt.Errorf("looking up agent: %w", err)
		}
		if ok {
			return id, nil
		}
		return uuid.Nil, ErrHandoffNoSuchAgent
	}
	id, err := models.FindAgentUserID(ctx, s.pool, tenantID, ref)
	if err != nil {
		return uuid.Nil, err
	}
	if id == uuid.Nil {
		return uuid.Nil, ErrHandoffNoSuchAgent
	}
	return id, nil
}

// handoffRows reads the stored list with the agents' names.
func (s *TaskService) handoffRows(ctx context.Context, tenantID, userID uuid.UUID) ([]HandoffTarget, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT h.agent_user_id, COALESCE(NULLIF(u.display_name, ''), u.id::text)
		FROM app_task_handoff_targets h
		JOIN users u ON u.tenant_id = h.tenant_id AND u.id = h.agent_user_id
		WHERE h.tenant_id = $1 AND h.user_id = $2
		ORDER BY lower(u.display_name), h.agent_user_id`, tenantID, userID)
	if err != nil {
		return nil, fmt.Errorf("listing handoff targets: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (HandoffTarget, error) {
		var t HandoffTarget
		err := row.Scan(&t.AgentUserID, &t.Name)
		return t, err
	})
}

// ListHandoffTargets is the person's own list, each entry marked with
// whether it still works.
func (s *TaskService) ListHandoffTargets(ctx context.Context, c *services.Caller) ([]HandoffTarget, error) {
	if err := requirePerson(c); err != nil {
		return nil, err
	}
	list, err := s.handoffRows(ctx, c.TenantID, c.UserID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		_, name, ok, err := s.sharedRole(ctx, c, list[i].AgentUserID)
		if err != nil {
			return nil, err
		}
		list[i].Assignable, list[i].Role = ok, name
	}
	return list, nil
}

// AddHandoffTarget puts an agent on the person's own list, if they could
// assign it a task themselves.
func (s *TaskService) AddHandoffTarget(ctx context.Context, c *services.Caller, ref string) (*HandoffTarget, error) {
	if err := requirePerson(c); err != nil {
		return nil, err
	}
	id, err := s.resolveAgent(ctx, c.TenantID, ref)
	if err != nil {
		return nil, err
	}
	_, role, ok, err := s.sharedRole(ctx, c, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrHandoffNotAssignable
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO app_task_handoff_targets (tenant_id, user_id, agent_user_id) VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, c.TenantID, c.UserID, id); err != nil {
		return nil, fmt.Errorf("adding a handoff target: %w", err)
	}
	return &HandoffTarget{AgentUserID: id, Name: s.userDisplayName(ctx, c.TenantID, id), Assignable: true, Role: role}, nil
}

// RemoveHandoffTarget takes an agent off the person's own list. It works
// on an entry that is no longer assignable, or whose agent was deleted.
func (s *TaskService) RemoveHandoffTarget(ctx context.Context, c *services.Caller, ref string) (string, error) {
	if err := requirePerson(c); err != nil {
		return "", err
	}
	list, err := s.handoffRows(ctx, c.TenantID, c.UserID)
	if err != nil {
		return "", err
	}
	ref = strings.TrimSpace(ref)
	for _, t := range list {
		if !strings.EqualFold(t.Name, ref) && t.AgentUserID.String() != ref {
			continue
		}
		if _, err := s.pool.Exec(ctx, `
			DELETE FROM app_task_handoff_targets WHERE tenant_id = $1 AND user_id = $2 AND agent_user_id = $3`,
			c.TenantID, c.UserID, t.AgentUserID); err != nil {
			return "", fmt.Errorf("removing a handoff target: %w", err)
		}
		return t.Name, nil
	}
	return "", ErrHandoffNoSuchAgent
}

// SetHandoffTargets makes the person's own list exactly the agents given
// (names or ids), in one transaction: either all of it changes or none.
// Entries already on the list stay, even ones no longer assignable, unless
// left out; each agent newly added must pass the add check.
func (s *TaskService) SetHandoffTargets(ctx context.Context, c *services.Caller, refs []string) error {
	if err := requirePerson(c); err != nil {
		return err
	}
	have, err := s.handoffRows(ctx, c.TenantID, c.UserID)
	if err != nil {
		return err
	}
	onList := map[uuid.UUID]bool{}
	for _, t := range have {
		onList[t.AgentUserID] = true
	}
	want := map[uuid.UUID]bool{}
	for _, ref := range refs {
		id, err := s.resolveAgent(ctx, c.TenantID, ref)
		if err != nil {
			return err
		}
		if !onList[id] {
			if _, _, ok, err := s.sharedRole(ctx, c, id); err != nil {
				return err
			} else if !ok {
				return ErrHandoffNotAssignable
			}
		}
		want[id] = true
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning handoff update: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	for id := range onList {
		if want[id] {
			continue
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM app_task_handoff_targets WHERE tenant_id = $1 AND user_id = $2 AND agent_user_id = $3`,
			c.TenantID, c.UserID, id); err != nil {
			return fmt.Errorf("removing a handoff target: %w", err)
		}
	}
	for id := range want {
		if _, err := tx.Exec(ctx, `
			INSERT INTO app_task_handoff_targets (tenant_id, user_id, agent_user_id) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, c.TenantID, c.UserID, id); err != nil {
			return fmt.Errorf("adding a handoff target: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// HandoffCandidates is every live agent the person could add: all the
// agents that pass the assign check, with those already on the list marked
// by the caller of this.
func (s *TaskService) HandoffCandidates(ctx context.Context, c *services.Caller) ([]HandoffTarget, error) {
	if err := requirePerson(c); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT u.id, COALESCE(NULLIF(u.display_name, ''), u.id::text)
		FROM agent_profiles p JOIN users u ON u.tenant_id = p.tenant_id AND u.id = p.user_id
		WHERE p.tenant_id = $1 AND p.deleted_at IS NULL AND p.enabled
		ORDER BY lower(u.display_name)`, c.TenantID)
	if err != nil {
		return nil, fmt.Errorf("listing agents: %w", err)
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (HandoffTarget, error) {
		var t HandoffTarget
		err := row.Scan(&t.AgentUserID, &t.Name)
		return t, err
	})
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, t := range all {
		_, name, ok, err := s.sharedRole(ctx, c, t.AgentUserID)
		if err != nil {
			return nil, err
		}
		if ok {
			t.Assignable, t.Role = true, name
			out = append(out, t)
		}
	}
	return out, nil
}

// onHandoffList reports whether the agent is on the person's list.
func (s *TaskService) onHandoffList(ctx context.Context, tenantID, userID, agentID uuid.UUID) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM app_task_handoff_targets
		               WHERE tenant_id = $1 AND user_id = $2 AND agent_user_id = $3)`,
		tenantID, userID, agentID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("checking the handoff list: %w", err)
	}
	return ok, nil
}

// FormatHandoffTargets renders list_handoff_targets for both surfaces.
func FormatHandoffTargets(list []HandoffTarget) string {
	if len(list) == 0 {
		return "Your handoff list is empty: no agent may be handed your mail. Add one with add_handoff_target."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d agent(s) your mail may be routed to:\n", len(list))
	for _, t := range list {
		fmt.Fprintf(&b, "- %s", t.Name)
		if t.Assignable {
			fmt.Fprintf(&b, " (via role %s)", t.Role)
		} else {
			b.WriteString(" (not usable now: it is off, or no longer shares a role with you)")
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
