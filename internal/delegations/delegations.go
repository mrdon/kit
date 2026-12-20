// Package delegations holds what a person has let a named agent do with
// their own data: read their mail, send from it. Only the person grants or
// revokes, for themselves (the Service methods take no other user); code
// that enforces a permission asks Has, which counts a delegation only
// while its agent is live and switched on.
package delegations

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/services"
)

// The permissions a person can delegate.
const (
	MailRead = "mail.read"
	MailSend = "mail.send"
)

// Permissions lists them, with what each lets the agent do.
var Permissions = map[string]string{
	MailRead: "read and search your mailbox",
	MailSend: "send email from your mailbox, each send approved by you on a card",
}

var (
	// ErrPeopleOnly: only a signed-in person manages delegations, and only their own.
	ErrPeopleOnly = errors.New("delegations belong to a person: only they can read, grant or revoke their own")
	// ErrNoSuchAgent: the name matches no live agent.
	ErrNoSuchAgent = errors.New("no agent by that name")
	// ErrUnknownPermission: not one of Permissions.
	ErrUnknownPermission = errors.New("unknown permission")
)

// OnRevoked is called after a person revokes a permission, so the agents
// app can cancel what the agent had waiting on it. Set once at startup.
var OnRevoked func(ctx context.Context, tenantID, userID, agentID uuid.UUID, permission string)

// Has reports whether the person has delegated the permission to the
// agent, and the agent is live and on.
func Has(ctx context.Context, pool *pgxpool.Pool, tenantID, userID, agentID uuid.UUID, permission string) (bool, error) {
	var ok bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM agent_delegations d
			JOIN agent_profiles p ON p.tenant_id = d.tenant_id AND p.user_id = d.agent_user_id
			WHERE d.tenant_id = $1 AND d.user_id = $2 AND d.agent_user_id = $3 AND d.permission = $4
			  AND p.enabled AND p.deleted_at IS NULL)`,
		tenantID, userID, agentID, permission).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("checking a delegation: %w", err)
	}
	return ok, nil
}

// HasAny reports whether the person has delegated anything to the agent.
func HasAny(ctx context.Context, pool *pgxpool.Pool, tenantID, userID, agentID uuid.UUID) (bool, error) {
	var ok bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM agent_delegations d
			JOIN agent_profiles p ON p.tenant_id = d.tenant_id AND p.user_id = d.agent_user_id
			WHERE d.tenant_id = $1 AND d.user_id = $2 AND d.agent_user_id = $3
			  AND p.enabled AND p.deleted_at IS NULL)`,
		tenantID, userID, agentID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("checking for a delegation: %w", err)
	}
	return ok, nil
}

// Delegation is one agent and what the person let it do.
type Delegation struct {
	AgentUserID uuid.UUID `json:"agent_user_id"`
	Name        string    `json:"name"`
	Permissions []string  `json:"permissions"`
	// Live is false while the agent is off or deleted: the delegation is
	// kept but does nothing.
	Live bool `json:"live"`
}

// Service is the person-facing side.
type Service struct{ pool *pgxpool.Pool }

// NewService returns a Service on pool.
func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

func requirePerson(c *services.Caller) error {
	if c == nil || c.AgentUser || !c.IsUser() || c.UserID == uuid.Nil {
		return ErrPeopleOnly
	}
	return nil
}

// List is the person's own delegations, one entry per agent.
func (s *Service) List(ctx context.Context, c *services.Caller) ([]Delegation, error) {
	if err := requirePerson(c); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT d.agent_user_id, COALESCE(NULLIF(u.display_name, ''), u.id::text), d.permission,
		       COALESCE(p.enabled AND p.deleted_at IS NULL, false)
		FROM agent_delegations d
		JOIN users u ON u.tenant_id = d.tenant_id AND u.id = d.agent_user_id
		LEFT JOIN agent_profiles p ON p.tenant_id = d.tenant_id AND p.user_id = d.agent_user_id
		WHERE d.tenant_id = $1 AND d.user_id = $2
		ORDER BY lower(u.display_name), d.agent_user_id, d.permission`, c.TenantID, c.UserID)
	if err != nil {
		return nil, fmt.Errorf("listing delegations: %w", err)
	}
	defer rows.Close()
	var out []Delegation
	for rows.Next() {
		var id uuid.UUID
		var name, perm string
		var live bool
		if err := rows.Scan(&id, &name, &perm, &live); err != nil {
			return nil, fmt.Errorf("reading a delegation: %w", err)
		}
		if n := len(out); n > 0 && out[n-1].AgentUserID == id {
			out[n-1].Permissions = append(out[n-1].Permissions, perm)
			continue
		}
		out = append(out, Delegation{AgentUserID: id, Name: name, Permissions: []string{perm}, Live: live})
	}
	return out, rows.Err()
}

// Candidates is every live, enabled agent the person could delegate to.
func (s *Service) Candidates(ctx context.Context, c *services.Caller) ([]Delegation, error) {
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
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Delegation, error) {
		d := Delegation{Live: true}
		err := row.Scan(&d.AgentUserID, &d.Name)
		return d, err
	})
}

func (s *Service) resolveAgent(ctx context.Context, tenantID uuid.UUID, ref string) (uuid.UUID, string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return uuid.Nil, "", ErrNoSuchAgent
	}
	var id uuid.UUID
	var name string
	q := `SELECT u.id, COALESCE(NULLIF(u.display_name, ''), u.id::text)
	      FROM users u JOIN agent_profiles p ON p.tenant_id = u.tenant_id AND p.user_id = u.id
	      WHERE u.tenant_id = $1 AND u.is_agent AND p.deleted_at IS NULL AND `
	var err error
	if uid, perr := uuid.Parse(ref); perr == nil {
		err = s.pool.QueryRow(ctx, q+`u.id = $2`, tenantID, uid).Scan(&id, &name)
	} else {
		err = s.pool.QueryRow(ctx, q+`lower(u.display_name) = lower($2)`, tenantID, ref).Scan(&id, &name)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, "", ErrNoSuchAgent
	}
	if err != nil {
		return uuid.Nil, "", fmt.Errorf("looking up agent: %w", err)
	}
	return id, name, nil
}

func checkPermission(p string) (string, error) {
	p = strings.TrimSpace(p)
	if _, ok := Permissions[p]; !ok {
		return "", fmt.Errorf("%w %q; the permissions are %s", ErrUnknownPermission, p, strings.Join(PermissionNames(), ", "))
	}
	return p, nil
}

// PermissionNames lists the permissions, sorted.
func PermissionNames() []string {
	names := make([]string, 0, len(Permissions))
	for n := range Permissions {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Resolve checks a grant without making it: the caller is a person, the
// permission is known and the agent exists and is live. It returns the
// agent's id and name and the permission as stored, so a card can name
// exactly what approving it would do.
func (s *Service) Resolve(ctx context.Context, c *services.Caller, agentRef, permission string) (agent uuid.UUID, name, perm string, err error) {
	if err = requirePerson(c); err != nil {
		return uuid.Nil, "", "", err
	}
	if perm, err = checkPermission(permission); err != nil {
		return uuid.Nil, "", "", err
	}
	agent, name, err = s.resolveAgent(ctx, c.TenantID, agentRef)
	return agent, name, perm, err
}

// Grant lets the agent do something with the person's own data. The
// person is c itself: there is no way to name another.
func (s *Service) Grant(ctx context.Context, c *services.Caller, agentRef, permission string) (string, error) {
	if err := requirePerson(c); err != nil {
		return "", err
	}
	perm, err := checkPermission(permission)
	if err != nil {
		return "", err
	}
	id, name, err := s.resolveAgent(ctx, c.TenantID, agentRef)
	if err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO agent_delegations (tenant_id, user_id, agent_user_id, permission) VALUES ($1, $2, $3, $4)
		ON CONFLICT DO NOTHING`, c.TenantID, c.UserID, id, perm); err != nil {
		return "", fmt.Errorf("granting a delegation: %w", err)
	}
	return name, nil
}

// Revoke takes a permission back. It works on an agent that is off or
// deleted, and on a permission that was never granted (nothing changes).
func (s *Service) Revoke(ctx context.Context, c *services.Caller, agentRef, permission string) (string, error) {
	if err := requirePerson(c); err != nil {
		return "", err
	}
	perm, err := checkPermission(permission)
	if err != nil {
		return "", err
	}
	id, name, err := s.resolveAgentAny(ctx, c.TenantID, agentRef)
	if err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM agent_delegations
		WHERE tenant_id = $1 AND user_id = $2 AND agent_user_id = $3 AND permission = $4`,
		c.TenantID, c.UserID, id, perm); err != nil {
		return "", fmt.Errorf("revoking a delegation: %w", err)
	}
	if OnRevoked != nil {
		OnRevoked(ctx, c.TenantID, c.UserID, id, perm)
	}
	return name, nil
}

// resolveAgentAny is resolveAgent, but also finds an agent that was deleted
// when the person has a delegation to it, so they can always take it back.
func (s *Service) resolveAgentAny(ctx context.Context, tenantID uuid.UUID, ref string) (uuid.UUID, string, error) {
	if id, name, err := s.resolveAgent(ctx, tenantID, ref); !errors.Is(err, ErrNoSuchAgent) {
		return id, name, err
	}
	ref = strings.TrimSpace(ref)
	var id uuid.UUID
	var name string
	err := s.pool.QueryRow(ctx, `
		SELECT u.id, COALESCE(NULLIF(u.display_name, ''), u.id::text) FROM users u
		WHERE u.tenant_id = $1 AND u.is_agent AND (u.id::text = $2 OR lower(u.display_name) = lower($2))
		LIMIT 1`, tenantID, ref).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, "", ErrNoSuchAgent
	}
	if err != nil {
		return uuid.Nil, "", fmt.Errorf("looking up agent: %w", err)
	}
	return id, name, nil
}

// SetFor makes the person's own set of permissions for one agent exactly
// perms (for the settings page): grants the new ones, revokes the rest.
func (s *Service) SetFor(ctx context.Context, c *services.Caller, agentRef string, perms []string) error {
	if err := requirePerson(c); err != nil {
		return err
	}
	cur, err := s.List(ctx, c)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, d := range cur {
		if strings.EqualFold(d.Name, agentRef) || d.AgentUserID.String() == agentRef {
			for _, p := range d.Permissions {
				have[p] = true
			}
		}
	}
	want := map[string]bool{}
	for _, p := range perms {
		if _, err := checkPermission(p); err != nil {
			return err
		}
		want[p] = true
	}
	for _, p := range PermissionNames() {
		switch {
		case want[p] && !have[p]:
			if _, err := s.Grant(ctx, c, agentRef, p); err != nil {
				return err
			}
		case !want[p] && have[p]:
			if _, err := s.Revoke(ctx, c, agentRef, p); err != nil {
				return err
			}
		}
	}
	return nil
}

// Format renders list_delegations for both surfaces.
func Format(list []Delegation) string {
	if len(list) == 0 {
		return "You have not delegated anything to an agent. Grant one with grant_delegation (" + strings.Join(PermissionNames(), ", ") + ")."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d agent(s) you have delegated to:\n", len(list))
	for _, d := range list {
		fmt.Fprintf(&b, "- %s: %s", d.Name, strings.Join(d.Permissions, ", "))
		if !d.Live {
			b.WriteString(" (inert now: the agent is off or deleted)")
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
