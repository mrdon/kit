package agents

// Rows and queries for agent_profiles and agent_tools. agent_runs lives in
// store_runs.go. Every query filters on tenant_id.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/models"
)

// querier is satisfied by *pgxpool.Pool and pgx.Tx.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Agent is a named agent: its users row joined to its profile.
type Agent struct {
	TenantID uuid.UUID
	UserID   uuid.UUID
	// Name is users.display_name, unique among the tenant's agents.
	Name string
	// Description is the charter: what the agent is for and how it works.
	Description  string
	DefaultModel string
	IconEmoji    string
	// HomeChannel is the Slack channel ID the agent may post in when its
	// task has no thread of its own. Empty: nowhere.
	HomeChannel    string
	Enabled        bool
	MaxTurnsPerRun int
	MaxRunsPerTask int
	DailyBudgetUSD float64
	CreatedBy      *uuid.UUID
	DeletedAt      *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
	SlackUserID    string
}

const agentColumns = `p.tenant_id, p.user_id, COALESCE(u.display_name, ''), p.description,
	p.default_model, p.icon_emoji, p.enabled, p.max_turns_per_run, p.max_runs_per_task,
	p.daily_budget_usd::float8, p.created_by, p.deleted_at, p.created_at, p.updated_at, u.slack_user_id, p.home_channel`

const agentFrom = ` FROM agent_profiles p JOIN users u ON u.id = p.user_id AND u.tenant_id = p.tenant_id `

func scanAgent(row pgx.Row) (*Agent, error) {
	a := &Agent{}
	err := row.Scan(&a.TenantID, &a.UserID, &a.Name, &a.Description, &a.DefaultModel,
		&a.IconEmoji, &a.Enabled, &a.MaxTurnsPerRun, &a.MaxRunsPerTask, &a.DailyBudgetUSD,
		&a.CreatedBy, &a.DeletedAt, &a.CreatedAt, &a.UpdatedAt, &a.SlackUserID, &a.HomeChannel)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // not found is not an error
	}
	if err != nil {
		return nil, fmt.Errorf("scanning agent: %w", err)
	}
	return a, nil
}

// getAgent loads one agent, deleted or not. Returns nil when the user is
// not an agent of this tenant.
func getAgent(ctx context.Context, q querier, tenantID, userID uuid.UUID) (*Agent, error) {
	return scanAgent(q.QueryRow(ctx,
		`SELECT `+agentColumns+agentFrom+`WHERE p.tenant_id = $1 AND p.user_id = $2`,
		tenantID, userID))
}

// getAgentByName finds a live agent by name, ignoring case.
func getAgentByName(ctx context.Context, q querier, tenantID uuid.UUID, name string) (*Agent, error) {
	return scanAgent(q.QueryRow(ctx,
		`SELECT `+agentColumns+agentFrom+`
		 WHERE p.tenant_id = $1 AND p.deleted_at IS NULL AND lower(u.display_name) = lower($2)`,
		tenantID, name))
}

// listAgents returns the tenant's live agents by name.
func listAgents(ctx context.Context, q querier, tenantID uuid.UUID) ([]Agent, error) {
	rows, err := q.Query(ctx,
		`SELECT `+agentColumns+agentFrom+`
		 WHERE p.tenant_id = $1 AND p.deleted_at IS NULL
		 ORDER BY lower(u.display_name)`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("listing agents: %w", err)
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// insertAgent creates the users row and its profile in one transaction.
// The users row is marked is_agent and given its display name and the
// tenant's timezone up front, so nothing ever asks Slack about it.
func insertAgent(ctx context.Context, tx pgx.Tx, a *Agent, timezone string) error {
	a.UserID = uuid.New()
	_, err := tx.Exec(ctx, `
		INSERT INTO users (id, tenant_id, slack_user_id, display_name, timezone, is_agent)
		VALUES ($1, $2, $3, $4, $5, true)`,
		a.UserID, a.TenantID, models.AgentSlackID(a.UserID), a.Name, timezone)
	if err != nil {
		return fmt.Errorf("creating agent user: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO agent_profiles (tenant_id, user_id, description, default_model, icon_emoji,
			enabled, max_turns_per_run, max_runs_per_task, daily_budget_usd, created_by, home_channel)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		a.TenantID, a.UserID, a.Description, a.DefaultModel, a.IconEmoji, a.Enabled,
		a.MaxTurnsPerRun, a.MaxRunsPerTask, a.DailyBudgetUSD, a.CreatedBy, a.HomeChannel)
	if err != nil {
		return fmt.Errorf("creating agent profile: %w", err)
	}
	return nil
}

// updateAgent writes every editable field of a live agent.
func updateAgent(ctx context.Context, tx pgx.Tx, a *Agent) error {
	_, err := tx.Exec(ctx,
		`UPDATE users SET display_name = $3 WHERE tenant_id = $1 AND id = $2 AND is_agent`,
		a.TenantID, a.UserID, a.Name)
	if err != nil {
		return fmt.Errorf("renaming agent: %w", err)
	}
	_, err = tx.Exec(ctx, `
		UPDATE agent_profiles SET description = $3, default_model = $4, icon_emoji = $5,
			enabled = $6, max_turns_per_run = $7, max_runs_per_task = $8,
			daily_budget_usd = $9, home_channel = $10, updated_at = now()
		WHERE tenant_id = $1 AND user_id = $2 AND deleted_at IS NULL`,
		a.TenantID, a.UserID, a.Description, a.DefaultModel, a.IconEmoji, a.Enabled,
		a.MaxTurnsPerRun, a.MaxRunsPerTask, a.DailyBudgetUSD, a.HomeChannel)
	if err != nil {
		return fmt.Errorf("updating agent profile: %w", err)
	}
	return nil
}

// softDeleteAgent retires an agent: disabled, stamped deleted, stripped of
// its roles and tools, and renamed so the name can be used again. The
// users row stays, so the tasks and comments it authored keep their author.
//
// It returns the bindings it removed, so the caller can run each kind's
// Deleted hook once the transaction has committed.
func softDeleteAgent(ctx context.Context, tx pgx.Tx, a *Agent) ([]TriggerBinding, error) {
	steps := []struct {
		what string
		sql  string
		args []any
	}{
		{"retiring agent profile", `UPDATE agent_profiles SET enabled = false, deleted_at = now(), updated_at = now()
			WHERE tenant_id = $1 AND user_id = $2`, []any{a.TenantID, a.UserID}},
		{"removing agent roles", `DELETE FROM user_roles WHERE tenant_id = $1 AND user_id = $2`,
			[]any{a.TenantID, a.UserID}},
		{"removing agent tools", `DELETE FROM agent_tools WHERE tenant_id = $1 AND agent_user_id = $2`,
			[]any{a.TenantID, a.UserID}},
		{"renaming deleted agent", `UPDATE users SET display_name = $3 WHERE tenant_id = $1 AND id = $2 AND is_agent`,
			[]any{a.TenantID, a.UserID, fmt.Sprintf("%s (deleted %s)", a.Name, a.UserID.String()[:8])}},
	}
	removed, err := removeAgentBindings(ctx, tx, a)
	if err != nil {
		return nil, err
	}
	for _, s := range steps {
		if _, err := tx.Exec(ctx, s.sql, s.args...); err != nil {
			return nil, fmt.Errorf("%s: %w", s.what, err)
		}
	}
	return removed, nil
}

// removeAgentBindings deletes the agent's trigger bindings, letting each
// kind drop what it keeps for them (a schedule's job) in the same
// transaction. It returns them for the Deleted hooks, which run after
// the commit (runDeletedHooks).
func removeAgentBindings(ctx context.Context, tx pgx.Tx, a *Agent) ([]TriggerBinding, error) {
	bs, err := listBindings(ctx, tx, a.TenantID, "", &a.UserID, false)
	if err != nil {
		return nil, err
	}
	for i := range bs {
		if kind, ok := agenthooks.TriggerKindByName(bs[i].Kind); ok && kind.Removed != nil {
			if err := kind.Removed(ctx, tx, bs[i].hook()); err != nil {
				return nil, fmt.Errorf("removing trigger binding: %w", err)
			}
		}
		if _, err := deleteBinding(ctx, tx, a.TenantID, bs[i].ID); err != nil {
			return nil, err
		}
	}
	return bs, nil
}

// runDeletedHooks tells each removed binding's kind it is gone, so it can
// drop what it kept (a mail trigger's pending batches, open batch tasks
// and mailbox rows). Best effort: the delete has already committed, so a
// failure is logged, not returned.
func runDeletedHooks(ctx context.Context, removed []TriggerBinding) {
	// The request may be over by the time a slow cleanup finishes.
	ctx, cancel := detached(ctx)
	defer cancel()
	for i := range removed {
		kind, ok := agenthooks.TriggerKindByName(removed[i].Kind)
		if !ok || kind.Deleted == nil {
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("a trigger kind's Deleted hook panicked", "kind", removed[i].Kind, "binding_id", removed[i].ID, "panic", r)
				}
			}()
			kind.Deleted(ctx, removed[i].hook())
		}()
	}
}

// grantTool records a grant. Granting twice is a no-op.
func grantTool(ctx context.Context, q querier, tenantID, agentID uuid.UUID, tool string, grantedBy uuid.UUID) error {
	_, err := q.Exec(ctx, `
		INSERT INTO agent_tools (tenant_id, agent_user_id, tool_name, granted_by)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (agent_user_id, tool_name) DO NOTHING`,
		tenantID, agentID, tool, grantedBy)
	if err != nil {
		return fmt.Errorf("granting tool: %w", err)
	}
	return nil
}

// revokeTool removes a grant and reports whether there was one.
func revokeTool(ctx context.Context, q querier, tenantID, agentID uuid.UUID, tool string) (bool, error) {
	tag, err := q.Exec(ctx,
		`DELETE FROM agent_tools WHERE tenant_id = $1 AND agent_user_id = $2 AND tool_name = $3`,
		tenantID, agentID, tool)
	if err != nil {
		return false, fmt.Errorf("revoking tool: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// listGrantedTools returns an agent's granted tool names, sorted.
func listGrantedTools(ctx context.Context, q querier, tenantID, agentID uuid.UUID) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT tool_name FROM agent_tools
		WHERE tenant_id = $1 AND agent_user_id = $2 ORDER BY tool_name`,
		tenantID, agentID)
	if err != nil {
		return nil, fmt.Errorf("listing granted tools: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scanning granted tool: %w", err)
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// agentRoles returns the roles an agent was explicitly given, by name. The
// implicit member role every user holds is left out on purpose: it is not
// something anyone decided about this agent, so it can't be what lets
// someone hand it work.
func agentRoles(ctx context.Context, q querier, tenantID, agentID uuid.UUID) (ids []uuid.UUID, names []string, err error) {
	rows, err := q.Query(ctx, `
		SELECT r.id, r.name FROM user_roles ur
		JOIN roles r ON r.id = ur.role_id AND r.tenant_id = ur.tenant_id
		WHERE ur.tenant_id = $1 AND ur.user_id = $2
		ORDER BY r.name`, tenantID, agentID)
	if err != nil {
		return nil, nil, fmt.Errorf("listing agent roles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, nil, fmt.Errorf("scanning agent role: %w", err)
		}
		ids = append(ids, id)
		names = append(names, name)
	}
	return ids, names, rows.Err()
}

// listUsableAgents returns the tenant's enabled agents with the roles each
// was explicitly given, in one query: it runs every time Kit's loop builds
// its tools for a person. roleIDs nil means every enabled agent (an
// admin); otherwise only agents holding at least one of those roles.
func listUsableAgents(ctx context.Context, q querier, tenantID uuid.UUID, roleIDs []uuid.UUID) ([]usableAgent, error) {
	rows, err := q.Query(ctx, `
		SELECT `+agentColumns+`,
			COALESCE(array_agg(r.id ORDER BY r.name) FILTER (WHERE r.id IS NOT NULL), '{}'),
			COALESCE(array_agg(r.name ORDER BY r.name) FILTER (WHERE r.id IS NOT NULL), '{}')
		`+agentFrom+`
		LEFT JOIN user_roles ur ON ur.user_id = p.user_id AND ur.tenant_id = p.tenant_id
		LEFT JOIN roles r ON r.id = ur.role_id AND r.tenant_id = p.tenant_id
		WHERE p.tenant_id = $1 AND p.deleted_at IS NULL AND p.enabled
		GROUP BY p.tenant_id, p.user_id, u.id
		HAVING $2::uuid[] IS NULL OR bool_or(ur.role_id = ANY($2))
		ORDER BY lower(u.display_name)`, tenantID, roleIDs)
	if err != nil {
		return nil, fmt.Errorf("listing usable agents: %w", err)
	}
	defer rows.Close()
	var out []usableAgent
	for rows.Next() {
		var a usableAgent
		err := rows.Scan(&a.TenantID, &a.UserID, &a.Name, &a.Description, &a.DefaultModel,
			&a.IconEmoji, &a.Enabled, &a.MaxTurnsPerRun, &a.MaxRunsPerTask, &a.DailyBudgetUSD,
			&a.CreatedBy, &a.DeletedAt, &a.CreatedAt, &a.UpdatedAt, &a.SlackUserID, &a.HomeChannel,
			&a.RoleIDs, &a.RoleNames)
		if err != nil {
			return nil, fmt.Errorf("scanning usable agent: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
