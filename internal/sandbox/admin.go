package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/auth/opaquetoken"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// registrationTTL is how long a registration token can be redeemed.
const registrationTTL = time.Hour

const (
	defaultMaxSessions = 2
	maxMaxSessions     = 16
)

var runnerNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// ErrNoSuchRunner is returned when a name or id matches no runner.
var ErrNoSuchRunner = errors.New("no such runner")

// RunnerStatus is a runner as an admin sees it.
type RunnerStatus struct {
	Runner
	// State is "online", "offline", "unknown" (presence could not be
	// checked), "pending" (token not yet redeemed),
	// "expired" (token lapsed unused) or "revoked".
	State string
	// Sessions is how many sessions are open on it, where this process
	// holds its connection.
	Sessions int
	RootMode string
	Limits   string
}

// NewRunner is what CreateRegistrationToken takes.
type NewRunner struct {
	Name        string
	MaxSessions int
	Labels      []string
}

// Registration is a fresh token and the pending runner it will register.
type Registration struct {
	Token     string
	Runner    *Runner
	ExpiresAt time.Time
}

func requireAdmin(c *services.Caller) error {
	if c == nil || !c.IsAdmin {
		return services.ErrForbidden
	}
	if c.UserID == uuid.Nil {
		// A registration token row needs an accountable person.
		return fmt.Errorf("%w: runners are managed by a signed-in admin", services.ErrForbidden)
	}
	return nil
}

func normalizeNewRunner(in NewRunner) (NewRunner, error) {
	in.Name = strings.ToLower(strings.TrimSpace(in.Name))
	if in.Name == "" {
		in.Name = "runner-" + uuid.NewString()[:6]
	}
	if !runnerNameRE.MatchString(in.Name) {
		return in, errors.New("runner name must be lowercase letters, digits and dashes, at most 40 characters")
	}
	if in.MaxSessions == 0 {
		in.MaxSessions = defaultMaxSessions
	}
	if in.MaxSessions < 1 || in.MaxSessions > maxMaxSessions {
		return in, fmt.Errorf("max_sessions must be between 1 and %d", maxMaxSessions)
	}
	labels := make([]string, 0, len(in.Labels))
	for _, l := range in.Labels {
		if l = strings.TrimSpace(l); l != "" && !slices.Contains(labels, l) {
			labels = append(labels, l)
		}
	}
	in.Labels = labels
	return in, nil
}

// CreateRegistrationToken mints a single-use token, valid for an hour and
// tied to the caller's tenant, and the pending runner it registers. The
// plaintext token is returned once and never stored.
func (s *Service) CreateRegistrationToken(ctx context.Context, c *services.Caller, in NewRunner) (*Registration, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	return s.createRegistration(ctx, c.TenantID, c.UserID, in)
}

func (s *Service) createRegistration(ctx context.Context, tenantID, userID uuid.UUID, in NewRunner) (*Registration, error) {
	in, err := normalizeNewRunner(in)
	if err != nil {
		return nil, err
	}
	token, hash, err := opaquetoken.New("kitreg_")
	if err != nil {
		return nil, fmt.Errorf("minting registration token: %w", err)
	}
	expires := time.Now().Add(registrationTTL)
	r, err := createPendingRunner(ctx, s.pool, Runner{
		TenantID: tenantID, Name: in.Name, Labels: in.Labels, MaxSessions: in.MaxSessions,
	}, userID, hash, expires)
	if err != nil {
		return nil, err
	}
	return &Registration{Token: token, Runner: r, ExpiresAt: expires}, nil
}

// List returns the tenant's runners with their live state.
func (s *Service) List(ctx context.Context, c *services.Caller) ([]RunnerStatus, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	rows, err := listRunners(ctx, s.pool, c.TenantID)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	// Presence is a convenience, and Redis being down must not take the
	// listing (and with it the revoke button) away: the runners are
	// still listed, with those this process cannot see marked unknown.
	online, presenceKnown := map[uuid.UUID]bool{}, true
	if s.presence != nil {
		got, err := s.presence.Online(ctx, c.TenantID, ids)
		if err != nil {
			slog.Warn("runner presence unavailable; listing without it", "error", err)
			presenceKnown = false
		} else {
			online = got
		}
	}
	live := s.hub.info(c.TenantID)
	out := make([]RunnerStatus, 0, len(rows))
	for _, r := range rows {
		li, here := live[r.ID]
		st := RunnerStatus{Runner: *r, State: runnerState(r, online[r.ID] || here)}
		if st.State == StateOffline && !presenceKnown {
			st.State = StateUnknown
		}
		if here {
			st.Sessions, st.RootMode, st.Limits = li.sessions, li.rootMode, li.limits
		}
		out = append(out, st)
	}
	return out, nil
}

// Runner states, as listings show them.
const (
	StateOnline  = "online"
	StateOffline = "offline"
	// StateUnknown: registered, not connected to this Kit process, and
	// the presence store (Redis) could not be asked.
	StateUnknown = "unknown"
)

func runnerState(r *Runner, online bool) string {
	switch {
	case r.RevokedAt != nil:
		return "revoked"
	case r.PublicKey == nil && (r.TokenExpiresAt == nil || r.TokenExpiresAt.Before(time.Now())):
		return "expired"
	case r.PublicKey == nil:
		return "pending"
	case online:
		return StateOnline
	default:
		return StateOffline
	}
}

// findRunner resolves a name or id to one of the tenant's live runners.
func (s *Service) findRunner(ctx context.Context, tenantID uuid.UUID, ref string) (*Runner, error) {
	ref = strings.TrimSpace(ref)
	rows, err := listRunners(ctx, s.pool, tenantID)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.RevokedAt == nil && (r.ID.String() == ref || strings.EqualFold(r.Name, ref)) {
			return r, nil
		}
	}
	return nil, ErrNoSuchRunner
}

// Revoke cuts one runner off: its key stops working, its socket is
// closed, and its sessions are lost. ref is the runner's name or id.
func (s *Service) Revoke(ctx context.Context, c *services.Caller, ref string) (*Runner, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	r, err := s.findRunner(ctx, c.TenantID, ref)
	if err != nil {
		return nil, err
	}
	if _, err := revokeRunner(ctx, s.pool, c.TenantID, r.ID); err != nil {
		return nil, err
	}
	s.cutRevoked(r.ID)
	return r, nil
}

// Revocation scopes for RevokeScope: the doc's two levels.
const (
	ScopeRegistrations = "registrations" // stop new registrations
	ScopeAll           = "all"           // and cut off every runner
)

// RevokeScope revokes across the tenant. ScopeRegistrations voids unused
// registration tokens, so no new runner can join. ScopeAll also revokes
// and disconnects every runner. It returns how many were affected.
func (s *Service) RevokeScope(ctx context.Context, c *services.Caller, scope string) (int, error) {
	if err := requireAdmin(c); err != nil {
		return 0, err
	}
	switch scope {
	case ScopeRegistrations:
		n, err := revokeRegistrations(ctx, s.pool, c.TenantID)
		return int(n), err
	case ScopeAll:
		ids, err := revokeAllRunners(ctx, s.pool, c.TenantID)
		if err != nil {
			return 0, err
		}
		for _, id := range ids {
			s.cutRevoked(id)
		}
		return len(ids), nil
	default:
		return 0, fmt.Errorf("scope must be %q or %q", ScopeRegistrations, ScopeAll)
	}
}

// devToken mints a registration token for the dev workspace's admin. Only
// reachable through the dev-only, loopback-only endpoint.
func (s *Service) devToken(ctx context.Context, slug, name string) (string, error) {
	tenant, err := s.devTenant(ctx, slug)
	if err != nil {
		return "", err
	}
	admin, err := models.FindAdminUser(ctx, s.pool, tenant.ID)
	if err != nil || admin == nil {
		return "", errors.New("that workspace has no admin user yet (run: make dev-setup)")
	}
	if name == "" {
		name = "dev-" + uuid.NewString()[:6]
	}
	reg, err := s.createRegistration(ctx, tenant.ID, admin.ID, NewRunner{Name: name})
	if err != nil {
		return "", err
	}
	return reg.Token, nil
}

func (s *Service) devTenant(ctx context.Context, slug string) (*models.Tenant, error) {
	if slug != "" {
		t, err := models.GetTenantBySlug(ctx, s.pool, slug)
		if err != nil || t == nil {
			return nil, errors.New("no workspace with that slug")
		}
		return t, nil
	}
	all, err := models.ListAllTenants(ctx, s.pool)
	if err != nil {
		return nil, fmt.Errorf("listing workspaces: %w", err)
	}
	if len(all) != 1 {
		return nil, fmt.Errorf("there are %d workspaces; pass ?slug= to pick one", len(all))
	}
	return &all[0], nil
}
