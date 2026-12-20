package agents

// AgentService is the one place named agents are created and changed.
// Every method here is admin-only; the run path (run.go, wake.go,
// finish.go) has its own entry points.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// Limits on what an admin can set, so a typo can't buy an unbounded run.
const (
	maxTurnsCeiling   = 100
	maxRunsCeiling    = 50
	maxBudgetUSD      = 1000.0
	defaultMaxTurns   = 20
	defaultMaxRuns    = 5
	defaultBudgetUSD  = 5.0
	maxNameLen        = 60
	maxDescriptionLen = 20000
)

// Errors the tool surfaces turn into user-facing text.
var (
	ErrAgentNotFound = errors.New("agent not found")
	ErrNameTaken     = errors.New("an agent with that name already exists")
	ErrToolUnknown   = errors.New("that tool can't be granted to an agent")
)

// AgentService manages agents, their roles and their tools.
type AgentService struct {
	pool  *pgxpool.Pool
	roles *services.RoleService
	// kicker wakes the scheduler after a run is queued. Nil in tests that
	// drive the scheduler by hand, and until Configure runs at startup:
	// the run is then picked up on the scheduler's next poll.
	kicker Kicker
	// work holds the sandbox workspaces of the runs in flight (workspace.go).
	work *workspaces
	// slack builds the tenant's Slack client for status reactions. Set by
	// the app at Init; nil in a bare service, which then leaves Slack
	// alone.
	slack SlackFactory
	// reflectSlots and background carry the status-reaction updates made
	// off a person's request path (reflectOutcomeDetached).
	reflectSlots chan struct{}
	background   sync.WaitGroup
}

// Kicker is the part of the scheduler the wake path needs.
type Kicker interface{ Kick() }

// NewService builds an AgentService on a pool.
func NewService(pool *pgxpool.Pool) *AgentService {
	return &AgentService{
		pool: pool, roles: services.NewRoleService(pool),
		work:         newWorkspaces(pool),
		reflectSlots: make(chan struct{}, maxDetachedReflects),
	}
}

// AgentDetail is an agent with what it may see and do.
type AgentDetail struct {
	Agent
	// Roles are the roles it was explicitly given. It also sees whatever
	// the implicit member role sees, as every user does.
	Roles []string
	// Granted are the tools in agent_tools.
	Granted []string
	// Effective is what a run may call: Granted plus alwaysTools.
	Effective []string
	// NeedsApproval are the granted tools that file an approval card.
	NeedsApproval []string
}

// CreateInput is what create_agent takes. Zero limits take the defaults.
type CreateInput struct {
	Name           string
	Description    string
	Model          string
	IconEmoji      string
	HomeChannel    string
	MaxTurnsPerRun int
	MaxRunsPerTask int
	DailyBudgetUSD *float64
}

// UpdateInput changes only the fields that are set.
type UpdateInput struct {
	Name           *string
	Description    *string
	Model          *string
	IconEmoji      *string
	HomeChannel    *string
	Enabled        *bool
	MaxTurnsPerRun *int
	MaxRunsPerTask *int
	DailyBudgetUSD *float64
}

func requireAdmin(c *services.Caller) error {
	if c == nil || !c.IsAdmin || c.AgentUser {
		return services.ErrForbidden
	}
	return nil
}

// Create makes a new agent: a users row marked is_agent plus its profile.
// It starts enabled, with no roles and no tools, so it can do nothing
// until an admin gives it some.
func (s *AgentService) Create(ctx context.Context, c *services.Caller, in CreateInput) (*AgentDetail, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	a := &Agent{
		TenantID:       c.TenantID,
		Name:           strings.TrimSpace(in.Name),
		Description:    strings.TrimSpace(in.Description),
		DefaultModel:   in.Model,
		IconEmoji:      strings.TrimSpace(in.IconEmoji),
		HomeChannel:    strings.TrimSpace(in.HomeChannel),
		Enabled:        true,
		MaxTurnsPerRun: in.MaxTurnsPerRun,
		MaxRunsPerTask: in.MaxRunsPerTask,
		DailyBudgetUSD: defaultBudgetUSD,
		CreatedBy:      &c.UserID,
	}
	if in.DailyBudgetUSD != nil {
		a.DailyBudgetUSD = *in.DailyBudgetUSD
	}
	if a.DefaultModel == "" {
		a.DefaultModel = DefaultModelRef
	}
	if a.MaxTurnsPerRun == 0 {
		a.MaxTurnsPerRun = defaultMaxTurns
	}
	if a.MaxRunsPerTask == 0 {
		a.MaxRunsPerTask = defaultMaxRuns
	}
	if err := validateAgent(a); err != nil {
		return nil, err
	}
	if err := s.checkName(ctx, c.TenantID, a.Name); err != nil {
		return nil, err
	}
	tenant, err := models.GetTenantByID(ctx, s.pool, c.TenantID)
	if err != nil || tenant == nil {
		return nil, fmt.Errorf("loading tenant: %w", errors.Join(err, services.ErrNotFound))
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error { return insertAgent(ctx, tx, a, tenant.Timezone) })
	if err != nil {
		return nil, nameTakenOr(err)
	}
	return s.detail(ctx, c.TenantID, a.UserID)
}

// Update changes an agent's charter, model, limits or enabled flag.
func (s *AgentService) Update(ctx context.Context, c *services.Caller, ref string, in UpdateInput) (*AgentDetail, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	wasEnabled, oldName := a.Enabled, a.Name
	applyUpdate(a, in)
	if err := validateAgent(a); err != nil {
		return nil, err
	}
	if !strings.EqualFold(a.Name, oldName) {
		if err := s.checkName(ctx, c.TenantID, a.Name); err != nil {
			return nil, err
		}
	}
	if err := s.inTx(ctx, func(tx pgx.Tx) error { return updateAgent(ctx, tx, a) }); err != nil {
		return nil, nameTakenOr(err)
	}
	if wasEnabled && !a.Enabled {
		// Switching an agent off has to stop what it already asked for: a
		// pending approval card would otherwise still run when approved.
		if err := s.withdraw(ctx, a, "", a.Name+" was disabled", false); err != nil {
			return nil, err
		}
	}
	return s.detail(ctx, c.TenantID, a.UserID)
}

func applyUpdate(a *Agent, in UpdateInput) {
	if in.Name != nil {
		a.Name = strings.TrimSpace(*in.Name)
	}
	if in.Description != nil {
		a.Description = strings.TrimSpace(*in.Description)
	}
	if in.Model != nil {
		a.DefaultModel = *in.Model
	}
	if in.IconEmoji != nil {
		a.IconEmoji = strings.TrimSpace(*in.IconEmoji)
	}
	if in.HomeChannel != nil {
		a.HomeChannel = strings.TrimSpace(*in.HomeChannel)
	}
	if in.Enabled != nil {
		a.Enabled = *in.Enabled
	}
	if in.MaxTurnsPerRun != nil {
		a.MaxTurnsPerRun = *in.MaxTurnsPerRun
	}
	if in.MaxRunsPerTask != nil {
		a.MaxRunsPerTask = *in.MaxRunsPerTask
	}
	if in.DailyBudgetUSD != nil {
		a.DailyBudgetUSD = *in.DailyBudgetUSD
	}
}

// validateAgent checks an agent before it is written, and canonicalises
// its model reference.
func validateAgent(a *Agent) error {
	switch {
	case a.Name == "":
		return errors.New("an agent needs a name")
	case len(a.Name) > maxNameLen:
		return fmt.Errorf("agent name is too long (max %d characters)", maxNameLen)
	case a.HomeChannel != "" && !slackChannelID.MatchString(a.HomeChannel):
		return errors.New("home_channel must be a Slack channel ID such as C0123ABCD (not a #name); pass an empty string for none")
	case len(a.Description) > maxDescriptionLen:
		return fmt.Errorf("description is too long (max %d characters)", maxDescriptionLen)
	case a.MaxTurnsPerRun < 1 || a.MaxTurnsPerRun > maxTurnsCeiling:
		return fmt.Errorf("max_turns_per_run must be between 1 and %d", maxTurnsCeiling)
	case a.MaxRunsPerTask < 1 || a.MaxRunsPerTask > maxRunsCeiling:
		return fmt.Errorf("max_runs_per_task must be between 1 and %d", maxRunsCeiling)
	case a.DailyBudgetUSD < 0 || a.DailyBudgetUSD > maxBudgetUSD:
		return fmt.Errorf("daily_budget_usd must be between 0 and %.0f", maxBudgetUSD)
	}
	ref, err := ParseModelRef(a.DefaultModel)
	if err != nil {
		return err
	}
	a.DefaultModel = ref.String()
	return nil
}

// Delete retires an agent. Its users row stays so what it wrote keeps an
// author; the name is freed for reuse.
func (s *AgentService) Delete(ctx context.Context, c *services.Caller, ref string) (*Agent, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	// Before the delete: the notes on its tasks are written as the agent,
	// which needs the roles the delete is about to remove.
	if err := s.withdraw(ctx, a, "", a.Name+" was deleted", true); err != nil {
		return nil, err
	}
	if err := s.inTx(ctx, func(tx pgx.Tx) error { return softDeleteAgent(ctx, tx, a) }); err != nil {
		return nil, err
	}
	return a, nil
}

// List returns the tenant's agents.
func (s *AgentService) List(ctx context.Context, c *services.Caller) ([]AgentDetail, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	agents, err := listAgents(ctx, s.pool, c.TenantID)
	if err != nil {
		return nil, err
	}
	out := make([]AgentDetail, 0, len(agents))
	for _, a := range agents {
		d, err := s.detail(ctx, c.TenantID, a.UserID)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, nil
}

// Get returns one agent by name or id.
func (s *AgentService) Get(ctx context.Context, c *services.Caller, ref string) (*AgentDetail, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	return s.detail(ctx, c.TenantID, a.UserID)
}

// GrantTool lets an agent call a tool. Only a tool with a declared effect
// can be granted; one that leaves Kit will ask for approval on every call.
func (s *AgentService) GrantTool(ctx context.Context, c *services.Caller, ref, tool string) (*AgentDetail, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	tool = strings.TrimSpace(tool)
	if !isGrantable(tool) {
		return nil, fmt.Errorf("%q: %w", tool, ErrToolUnknown)
	}
	if err := grantTool(ctx, s.pool, c.TenantID, a.UserID, tool, c.UserID); err != nil {
		return nil, err
	}
	if err := s.refreshLivePolicies(ctx, a); err != nil {
		return nil, err
	}
	return s.detail(ctx, c.TenantID, a.UserID)
}

// RevokeTool takes a tool away, at once: live runs get the new policy,
// pending approval cards that would call the tool are cancelled, and a
// run that was waiting on one of them ends with a note on its task.
func (s *AgentService) RevokeTool(ctx context.Context, c *services.Caller, ref, tool string) (*AgentDetail, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	tool = strings.TrimSpace(tool)
	found, err := revokeTool(ctx, s.pool, c.TenantID, a.UserID, tool)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%s doesn't have %q", a.Name, tool)
	}
	if err := s.refreshLivePolicies(ctx, a); err != nil {
		return nil, err
	}
	why := fmt.Sprintf("%s was taken away from %s while it was waiting for approval to use it", tool, a.Name)
	if err := s.withdraw(ctx, a, tool, why, false); err != nil {
		return nil, err
	}
	return s.detail(ctx, c.TenantID, a.UserID)
}

// SetRoles makes an agent's explicit roles exactly this list. Roles are
// its data scope, so admin is refused; member is implicit and ignored.
func (s *AgentService) SetRoles(ctx context.Context, c *services.Caller, ref string, roles []string) (*AgentDetail, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, r := range roles {
		r = strings.TrimSpace(r)
		switch r {
		case "", models.RoleMember:
			continue
		case models.RoleAdmin:
			return nil, services.ErrAgentAdmin
		}
		exists, err := models.RoleExists(ctx, s.pool, c.TenantID, r)
		if err != nil {
			return nil, fmt.Errorf("checking role: %w", err)
		}
		if !exists {
			return nil, fmt.Errorf("%q: %w", r, services.ErrRoleNotFound)
		}
		want[r] = true
	}
	_, have, err := agentRoles(ctx, s.pool, c.TenantID, a.UserID)
	if err != nil {
		return nil, err
	}
	for _, r := range have {
		if !want[r] {
			if err := s.roles.Unassign(ctx, c, a.SlackUserID, r); err != nil {
				return nil, fmt.Errorf("removing role %q: %w", r, err)
			}
		}
	}
	for r := range want {
		if !slices.Contains(have, r) {
			if err := s.roles.Assign(ctx, c, a.SlackUserID, r); err != nil {
				return nil, fmt.Errorf("adding role %q: %w", r, err)
			}
		}
	}
	return s.detail(ctx, c.TenantID, a.UserID)
}

// EffectiveTools is what a run of this agent may call: its grants plus
// load_skill, load_skill_file and the tool that ends a run.
func (s *AgentService) EffectiveTools(ctx context.Context, tenantID, agentID uuid.UUID) ([]string, error) {
	granted, err := listGrantedTools(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return nil, err
	}
	return effectiveTools(granted), nil
}

// resolveForAdmin finds a live agent by id or name for an admin caller.
func (s *AgentService) resolveForAdmin(ctx context.Context, c *services.Caller, ref string) (*Agent, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	return s.resolve(ctx, c.TenantID, ref)
}

// resolve finds a live agent by id or name.
func (s *AgentService) resolve(ctx context.Context, tenantID uuid.UUID, ref string) (*Agent, error) {
	ref = strings.TrimSpace(ref)
	var a *Agent
	var err error
	if id, perr := uuid.Parse(ref); perr == nil {
		a, err = getAgent(ctx, s.pool, tenantID, id)
	} else {
		a, err = getAgentByName(ctx, s.pool, tenantID, ref)
	}
	if err != nil {
		return nil, err
	}
	if a == nil || a.DeletedAt != nil {
		return nil, fmt.Errorf("%q: %w", ref, ErrAgentNotFound)
	}
	return a, nil
}

func (s *AgentService) detail(ctx context.Context, tenantID, agentID uuid.UUID) (*AgentDetail, error) {
	a, err := getAgent(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, ErrAgentNotFound
	}
	_, roles, err := agentRoles(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return nil, err
	}
	granted, err := listGrantedTools(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return nil, err
	}
	return &AgentDetail{
		Agent:         *a,
		Roles:         roles,
		Granted:       granted,
		Effective:     effectiveTools(granted),
		NeedsApproval: compilePolicy(granted, false).ForceGate,
	}, nil
}

func (s *AgentService) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing: %w", err)
	}
	return nil
}

// nameTakenOr maps the unique-name index violation to ErrNameTaken.
func nameTakenOr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "users_agent_name_unique" {
		return ErrNameTaken
	}
	return err
}
