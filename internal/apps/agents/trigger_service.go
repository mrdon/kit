package agents

// Managing trigger bindings and opt-ins. One implementation behind both
// tool surfaces (trigger_tools.go).
//
// Who may do what: an admin, or a member of the binding's role, makes,
// changes and deletes a binding. Only the person themselves sets their own
// opt-in. An agent can do none of it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/services"
)

// Errors a caller can act on.
var (
	ErrBindingForbidden = errors.New("only an admin or a member of the binding's role can change a trigger binding")
	ErrBindingNotFound  = errors.New("no such trigger binding; list_trigger_bindings shows the ones there are")
)

// BindingInput is what create_trigger_binding and update_trigger_binding
// take. On update, nil fields are left alone.
type BindingInput struct {
	Kind     string
	Agent    *string
	Role     *string
	Settings json.RawMessage
	Enabled  *bool
}

func canEditRole(c *services.Caller, roleID uuid.UUID) bool {
	return c != nil && !c.AgentUser && (c.IsAdmin || slices.Contains(c.RoleIDs, roleID))
}

// CreateBinding connects a trigger kind to an agent and a role.
func (s *AgentService) CreateBinding(ctx context.Context, c *services.Caller, in BindingInput) (*TriggerBinding, error) {
	if c == nil || c.AgentUser {
		return nil, ErrBindingForbidden
	}
	kind, ok := agenthooks.TriggerKindByName(strings.TrimSpace(in.Kind))
	if !ok {
		return nil, fmt.Errorf("no trigger kind %q; list_trigger_kinds shows the ones there are", in.Kind)
	}
	if in.Agent == nil || in.Role == nil {
		return nil, errors.New("agent and role are required")
	}
	b := &TriggerBinding{
		ID: uuid.New(), TenantID: c.TenantID, Kind: kind.Name, Settings: in.Settings, Enabled: true, CreatedBy: &c.UserID,
	}
	if in.Enabled != nil {
		b.Enabled = *in.Enabled
	}
	if err := s.applyBinding(ctx, c, b, kind, in, true); err != nil {
		return nil, err
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if err := singleBindingCheck(ctx, tx, kind, b); err != nil {
			return err
		}
		if err := insertBinding(ctx, tx, b); err != nil {
			return err
		}
		return savedHook(ctx, tx, kind, b)
	})
	if err != nil {
		return nil, err
	}
	return getBinding(ctx, s.pool, c.TenantID, b.ID)
}

// UpdateBinding changes a binding. Only the fields passed change.
func (s *AgentService) UpdateBinding(ctx context.Context, c *services.Caller, id uuid.UUID, in BindingInput) (*TriggerBinding, error) {
	b, err := s.bindingFor(ctx, c, id)
	if err != nil {
		return nil, err
	}
	kind, ok := agenthooks.TriggerKindByName(b.Kind)
	if !ok {
		return nil, fmt.Errorf("trigger kind %q is no longer available", b.Kind)
	}
	oldAgent, oldRole := b.AgentUserID, b.RoleID
	if in.Enabled != nil {
		b.Enabled = *in.Enabled
	}
	if in.Settings == nil {
		in.Settings = b.Settings
	}
	if err := s.applyBinding(ctx, c, b, kind, in, false); err != nil {
		return nil, err
	}
	// People opted in to one agent and role, not to wherever it is pointed
	// next: a personal binding that moves starts with nobody opted in.
	repointed := kind.Personal && (b.AgentUserID != oldAgent || b.RoleID != oldRole)
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		if err := updateBinding(ctx, tx, b, c.UserID); err != nil {
			return err
		}
		if err := savedHook(ctx, tx, kind, b); err != nil {
			return err
		}
		if repointed {
			return clearOptins(ctx, tx, b.TenantID, b.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return getBinding(ctx, s.pool, c.TenantID, b.ID)
}

// DeleteBinding removes a binding. Tasks it opened are kept.
func (s *AgentService) DeleteBinding(ctx context.Context, c *services.Caller, id uuid.UUID) error {
	b, err := s.bindingFor(ctx, c, id)
	if err != nil {
		return err
	}
	kind, known := agenthooks.TriggerKindByName(b.Kind)
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		if known && kind.Removed != nil {
			if err := kind.Removed(ctx, tx, b.hook()); err != nil {
				return err
			}
		}
		_, err := deleteBinding(ctx, tx, c.TenantID, b.ID)
		return err
	})
	if err != nil {
		return err
	}
	runDeletedHooks(ctx, []TriggerBinding{*b})
	return nil
}

// singleBindingCheck refuses a second binding of a kind that allows one
// per workspace. The advisory lock makes two creates at once take turns.
func singleBindingCheck(ctx context.Context, tx pgx.Tx, kind agenthooks.TriggerKind, b *TriggerBinding) error {
	if !kind.SingleBinding {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "trigger-single:"+b.TenantID.String()+":"+kind.Name); err != nil {
		return fmt.Errorf("locking for a single binding: %w", err)
	}
	var existing uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM trigger_bindings WHERE tenant_id = $1 AND kind = $2 LIMIT 1`, b.TenantID, kind.Name).Scan(&existing)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking for an existing binding: %w", err)
	}
	return fmt.Errorf("a workspace can have only one %s trigger, and binding %s is it; change or delete that one instead", kind.Name, existing)
}

// savedHook lets the kind keep what it holds for a binding in step with
// it, in the transaction that writes the binding.
func savedHook(ctx context.Context, tx pgx.Tx, kind agenthooks.TriggerKind, b *TriggerBinding) error {
	if kind.Saved == nil {
		return nil
	}
	return kind.Saved(ctx, tx, b.hook(), b.Enabled)
}

// bindingFor loads a binding the caller may edit.
func (s *AgentService) bindingFor(ctx context.Context, c *services.Caller, id uuid.UUID) (*TriggerBinding, error) {
	if c == nil || c.AgentUser {
		return nil, ErrBindingForbidden
	}
	b, err := getBinding(ctx, s.pool, c.TenantID, id)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, ErrBindingNotFound
	}
	if !canEditRole(c, b.RoleID) {
		return nil, ErrBindingForbidden
	}
	return b, nil
}

// applyBinding resolves and checks the agent, role and settings in in,
// writes them onto b, and runs the checks a binding must pass to be
// saved: the caller may use the role, the agent has it, the settings are
// the kind's, and the untrusted-input guard. A change that leaves the
// binding disabled is let through, so a broken binding can be switched off.
func (s *AgentService) applyBinding(ctx context.Context, c *services.Caller, b *TriggerBinding, kind agenthooks.TriggerKind, in BindingInput, creating bool) error {
	if in.Agent != nil {
		a, err := s.resolve(ctx, c.TenantID, *in.Agent)
		if err != nil {
			return err
		}
		b.AgentUserID = a.UserID
	}
	if in.Role != nil {
		id, err := services.ResolveRoleID(ctx, s.pool, c.TenantID, strings.TrimSpace(*in.Role))
		if err != nil {
			return fmt.Errorf("role %q: %w", *in.Role, err)
		}
		b.RoleID = id
	}
	if !canEditRole(c, b.RoleID) {
		return ErrBindingForbidden
	}
	if len(in.Settings) == 0 {
		in.Settings = json.RawMessage(`{}`)
	}
	if string(bytes.TrimSpace(in.Settings)) == "null" {
		in.Settings = json.RawMessage(`{}`)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(in.Settings, &obj); err != nil || obj == nil {
		return errors.New("settings must be a JSON object")
	}
	if kind.Validate != nil {
		if err := kind.Validate(in.Settings); err != nil {
			return fmt.Errorf("settings: %w", err)
		}
	}
	b.Settings = in.Settings
	if why, err := s.bindingRefusal(ctx, b, kind); err != nil || (why != "" && (creating || b.Enabled)) {
		return errors.Join(err, refusalErr(why))
	}
	return nil
}

func refusalErr(why string) error {
	if why == "" {
		return nil
	}
	return errors.New(why)
}

// SetOptin records the caller's own choice about a binding of a personal
// kind. Nobody can set it for someone else.
func (s *AgentService) SetOptin(ctx context.Context, c *services.Caller, bindingID uuid.UUID, on bool) (*TriggerBinding, error) {
	if c == nil || c.AgentUser {
		return nil, services.ErrForbidden
	}
	b, err := getBinding(ctx, s.pool, c.TenantID, bindingID)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, ErrBindingNotFound
	}
	if kind, ok := agenthooks.TriggerKindByName(b.Kind); !ok || !kind.Personal {
		return nil, errors.New("that trigger does not read anyone's own data, so there is nothing to opt in to")
	}
	if err := setOptin(ctx, s.pool, c.TenantID, b.ID, c.UserID, on); err != nil {
		return nil, err
	}
	return b, nil
}

// BindingView is a binding as a caller may see it.
type BindingView struct {
	TriggerBinding
	AgentName string
	RoleName  string
	Personal  bool
	// CanEdit: the caller may change or delete it; only then are its
	// settings shown.
	CanEdit bool
	// OptedIn: the caller's own switch, for a personal kind.
	OptedIn bool
	// OptedInCount is how many people have it switched on; set only for
	// a personal binding the caller may edit.
	OptedInCount int
}

// ListBindings lists the bindings a caller may see: an admin sees all;
// anyone else sees those of their roles, and every personal one (so they
// can find what asks to read their data).
func (s *AgentService) ListBindings(ctx context.Context, c *services.Caller, kind, agentRef string) ([]BindingView, error) {
	if c == nil || c.AgentUser {
		return nil, services.ErrForbidden
	}
	var agentID *uuid.UUID
	if strings.TrimSpace(agentRef) != "" {
		a, err := s.resolve(ctx, c.TenantID, agentRef)
		if err != nil {
			return nil, err
		}
		agentID = &a.UserID
	}
	all, err := listBindings(ctx, s.pool, c.TenantID, strings.TrimSpace(kind), agentID, false)
	if err != nil {
		return nil, err
	}
	var out []BindingView
	for i := range all {
		k, _ := agenthooks.TriggerKindByName(all[i].Kind)
		v := BindingView{TriggerBinding: all[i], Personal: k.Personal, CanEdit: canEditRole(c, all[i].RoleID)}
		if !v.CanEdit && !v.Personal {
			continue
		}
		s.decorate(ctx, c, &v)
		out = append(out, v)
	}
	return out, nil
}

func (s *AgentService) decorate(ctx context.Context, c *services.Caller, v *BindingView) {
	if a, err := getAgent(ctx, s.pool, c.TenantID, v.AgentUserID); err == nil && a != nil {
		v.AgentName = a.Name
	}
	_ = s.pool.QueryRow(ctx, `SELECT name FROM roles WHERE tenant_id = $1 AND id = $2`,
		c.TenantID, v.RoleID).Scan(&v.RoleName)
	if v.Personal {
		v.OptedIn = hasOptedIn(ctx, s.pool, c.TenantID, v.ID, c.UserID)
	}
	if v.Personal && v.CanEdit {
		if people, err := optedIn(ctx, s.pool, c.TenantID, v.ID); err == nil {
			v.OptedInCount = len(people)
		}
	}
	if !v.CanEdit {
		v.Settings, v.LastError = nil, ""
	}
}
