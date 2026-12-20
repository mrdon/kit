package events

// The promo copywriter: an agent that drafts the copy for a due promo
// item. Off unless an admin names the agent for the workspace; with no
// setting the promo list is worked by hand exactly as before.
//
// The events app never imports the agents app. It opens tasks through the
// task app's code trigger and hears the answer to a draft through
// agenthooks, so everything here still works (as a no-op) with no agents
// app at all.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/services"
)

// BuiltinCopywriter is the kind add_builtin_agent knows the Copywriter by.
const BuiltinCopywriter = "copywriter"

const toolPromoCopywriter = "events_promo_copywriter"

func init() {
	eventsTools = append(eventsTools, services.ToolMeta{
		Name: toolPromoCopywriter,
		Description: "Show, set or clear the agent that drafts promotion copy. When one is set, Kit opens a task for it for each promo item " +
			"that comes due; it drafts the post onto a decision card for the role's people, and approving the card marks the item done " +
			"(declining leaves it due). With none set the promotion list is worked by hand. Call with no arguments to see the current setting.",
		Schema: services.Props(map[string]any{
			"agent": services.Field("string", "Name of the agent to draft promo copy (add_builtin_agent kind=copywriter makes one)."),
			"role":  services.Field("string", "Role whose people approve the drafts. The agent must work in it. Required with agent."),
			"off":   services.Field("boolean", "True to stop: no new drafts are asked for. Drafts already filed can still be answered."),
		}),
		AdminOnly: true,
	})
	agenthooks.RegisterBuiltin(agenthooks.Builtin{
		Kind:    BuiltinCopywriter,
		Name:    "Copywriter",
		Summary: "Drafts the copy for each promotion that comes due, onto a card for approval.",
		Charter: strings.TrimSpace(mustRender("system_charter_copywriter.tmpl", nil)),
		Model:   "anthropic:sonnet",
		Tools:   []string{"get_event", "list_events", "list_posters", "get_poster", "create_decision"},
		// It is handed tasks, and a task lives in a role.
		NeedsRole: true,
		NextStep: "to have {agent} draft promo copy, call events_promo_copywriter with agent=\"{agent}\" and role set to one of its roles. " +
			"To stop, call events_promo_copywriter with off=true.",
		Status: copywriterStatus,
		Switch: copywriterSwitch,
	})
}

// copywriterStatus is the Copywriter built-in's console status: on when
// this agent is the one set to draft promo copy.
func copywriterStatus(ctx context.Context, tenantID, agentUserID uuid.UUID) (agenthooks.BuiltinStatus, error) {
	if instance == nil || instance.pool == nil {
		return agenthooks.BuiltinStatus{}, errors.New("events app not initialised")
	}
	cur, ok, err := getCopywriter(ctx, instance.pool, tenantID)
	switch {
	case err != nil:
		return agenthooks.BuiltinStatus{}, err
	case !ok:
		return agenthooks.BuiltinStatus{Detail: "Promo copy drafting is off.", Legacy: "The promotion list is worked by hand."}, nil
	case cur.AgentUserID != agentUserID:
		return agenthooks.BuiltinStatus{Detail: "Promo copy is drafted by " + cur.AgentName + ", not this agent."}, nil
	}
	return agenthooks.BuiltinStatus{
		On:     true,
		Detail: fmt.Sprintf("Drafts a post for each promo item that comes due, for approval by the %s role.", cur.RoleName),
		Legacy: "Items it has not drafted yet can still be worked by hand on the promotion list.",
	}, nil
}

// copywriterSwitch is the console's on/off for the Copywriter: the same
// code as the events_promo_copywriter tool, with the same checks.
func copywriterSwitch(ctx context.Context, c *services.Caller, sw agenthooks.BuiltinSwitch) (string, error) {
	if instance == nil || instance.svc == nil {
		return "", errors.New("events app not initialised")
	}
	if !sw.On {
		cur, ok, err := getCopywriter(ctx, instance.pool, c.TenantID)
		if err != nil {
			return "", err
		}
		if !ok || cur.AgentUserID != sw.AgentUserID {
			return "Promo copy drafting was not on for " + sw.AgentName + ".", nil
		}
	}
	raw, err := json.Marshal(map[string]any{"agent": sw.AgentName, "role": sw.Role, "off": !sw.On})
	if err != nil {
		return "", fmt.Errorf("encoding the switch: %w", err)
	}
	return corePromoCopywriter(ctx, c, instance.svc, raw)
}

// copywriterSetting is a workspace's promo copywriter.
type copywriterSetting struct {
	AgentUserID uuid.UUID
	AgentName   string
	RoleName    string
}

// getCopywriter returns the workspace's setting; ok is false when there
// is none. The role is held by id, so its name here is its name now.
func getCopywriter(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (s copywriterSetting, ok bool, err error) {
	err = pool.QueryRow(ctx, `
		SELECT c.agent_user_id, COALESCE(u.display_name, ''), COALESCE(r.name, c.role_name)
		FROM app_event_promo_copywriter c
		JOIN users u ON u.id = c.agent_user_id AND u.tenant_id = c.tenant_id
		LEFT JOIN roles r ON r.id = c.role_id AND r.tenant_id = c.tenant_id
		WHERE c.tenant_id = $1`, tenantID).Scan(&s.AgentUserID, &s.AgentName, &s.RoleName)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, false, nil
	}
	if err != nil {
		return s, false, fmt.Errorf("loading promo copywriter: %w", err)
	}
	return s, true, nil
}

// hasCopywriter is the scheduled task's AppliesTo.
func (a *App) hasCopywriter(ctx context.Context, tenantID uuid.UUID) bool {
	if a.pool == nil || !apps.IsEnabled(ctx, tenantID, AppName) {
		return false
	}
	_, ok, err := getCopywriter(ctx, a.pool, tenantID)
	return err == nil && ok
}

// findAgentInRole resolves an agent by name and checks it works in the
// role. Read straight from the tables: the agents app is not imported.
func findAgentInRole(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, name, role string) (agentRole, error) {
	var (
		out    agentRole
		roleID *uuid.UUID
	)
	err := pool.QueryRow(ctx, `
		SELECT u.id, COALESCE(u.display_name, ''), r.id, COALESCE(r.name, '')
		FROM users u
		JOIN agent_profiles p ON p.user_id = u.id AND p.tenant_id = u.tenant_id
		LEFT JOIN roles r ON r.tenant_id = u.tenant_id AND lower(r.name) = lower($3)
			AND EXISTS (SELECT 1 FROM user_roles ur
			            WHERE ur.tenant_id = u.tenant_id AND ur.user_id = u.id AND ur.role_id = r.id)
		WHERE u.tenant_id = $1 AND u.is_agent AND p.deleted_at IS NULL AND lower(u.display_name) = lower($2)`,
		tenantID, strings.TrimSpace(name), strings.TrimSpace(role)).Scan(&out.AgentUserID, &out.AgentName, &roleID, &out.RoleName)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, invalid("there is no agent named %q", name)
	}
	if err != nil {
		return out, fmt.Errorf("looking up agent: %w", err)
	}
	if roleID == nil {
		return out, invalid("%s does not work in the %q role; give it that role with set_agent_roles first", out.AgentName, role)
	}
	out.RoleID = *roleID
	return out, nil
}

// agentRole is an agent and one role it works in.
type agentRole struct {
	AgentUserID uuid.UUID
	AgentName   string
	RoleID      uuid.UUID
	RoleName    string
}

// corePromoCopywriter backs events_promo_copywriter on both surfaces.
func corePromoCopywriter(ctx context.Context, caller *services.Caller, svc *Service, raw json.RawMessage) (string, error) {
	if !caller.IsAdmin {
		return "Only admins can change who drafts promo copy.", nil
	}
	var in struct {
		Agent string `json:"agent"`
		Role  string `json:"role"`
		Off   bool   `json:"off"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("parsing input: %w", err)
	}
	switch {
	case in.Off:
		if _, err := svc.pool.Exec(ctx, `DELETE FROM app_event_promo_copywriter WHERE tenant_id = $1`, caller.TenantID); err != nil {
			return "", fmt.Errorf("clearing promo copywriter: %w", err)
		}
		return "Promo copy drafting is off. No new drafts will be asked for; the promotion list is worked by hand.", nil
	case strings.TrimSpace(in.Agent) == "":
		cur, ok, err := getCopywriter(ctx, svc.pool, caller.TenantID)
		if err != nil {
			return "", err
		}
		if !ok {
			return "Promo copy drafting is off: no agent is set. The promotion list is worked by hand.", nil
		}
		return fmt.Sprintf("Promo copy is drafted by %s, for approval by the %s role.", cur.AgentName, cur.RoleName), nil
	case strings.TrimSpace(in.Role) == "":
		return "Say which role approves the drafts (role).", nil
	}
	ar, err := findAgentInRole(ctx, svc.pool, caller.TenantID, in.Agent, in.Role)
	if err != nil {
		return userError(err)
	}
	if _, err := svc.pool.Exec(ctx, `
		INSERT INTO app_event_promo_copywriter (tenant_id, agent_user_id, role_id, role_name, set_by)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (tenant_id) DO UPDATE SET agent_user_id = EXCLUDED.agent_user_id, role_id = EXCLUDED.role_id,
			role_name = EXCLUDED.role_name, set_by = EXCLUDED.set_by, created_at = now()`,
		caller.TenantID, ar.AgentUserID, ar.RoleID, ar.RoleName, caller.UserID); err != nil {
		return "", fmt.Errorf("saving promo copywriter: %w", err)
	}
	return fmt.Sprintf("%s now drafts promo copy, for approval by the %s role. A task is opened for each item as it comes due, "+
		"starting with what is due now. Turn it off with off=true.", ar.AgentName, ar.RoleName), nil
}

// dispatchExtras handles the tools declared outside tools.go; ok is false
// for any other name.
func dispatchExtras(ctx context.Context, caller *services.Caller, svc *Service, name string, raw json.RawMessage) (string, bool, error) {
	if name == toolPromoCopywriter {
		out, err := corePromoCopywriter(ctx, caller, svc, raw)
		return out, true, err
	}
	return dispatchTopperLibrary(ctx, caller, name, raw)
}
