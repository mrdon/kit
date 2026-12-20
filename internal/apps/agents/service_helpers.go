package agents

// Small helpers shared by the AgentService methods.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// recorded writes the version for a change just made to an agent and
// returns the agent as it now is.
func (s *AgentService) recorded(ctx context.Context, c *services.Caller, agentID uuid.UUID) (*AgentDetail, error) {
	if err := s.recordVersion(ctx, c, agentID); err != nil {
		return nil, err
	}
	return s.detail(ctx, c.TenantID, agentID)
}

// checkRoles validates a list of roles for an agent and returns it as a
// set: each must exist, admin is refused, member is implicit and dropped.
func (s *AgentService) checkRoles(ctx context.Context, tenantID uuid.UUID, roles []string) (map[string]bool, error) {
	want := map[string]bool{}
	for _, r := range roles {
		r = strings.TrimSpace(r)
		switch r {
		case "", models.RoleMember:
			continue
		case models.RoleAdmin:
			return nil, services.ErrAgentAdmin
		}
		exists, err := models.RoleExists(ctx, s.pool, tenantID, r)
		if err != nil {
			return nil, fmt.Errorf("checking role: %w", err)
		}
		if !exists {
			return nil, fmt.Errorf("%q: %w", r, services.ErrRoleNotFound)
		}
		want[r] = true
	}
	return want, nil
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

// taskOfJob is agenthooks.TaskOfJob: the task the run carried by a job is
// working, when it has one.
func (s *AgentService) taskOfJob(ctx context.Context, tenantID, jobID uuid.UUID) (uuid.UUID, bool, error) {
	run, err := getRunByJob(ctx, s.pool, tenantID, jobID)
	if err != nil {
		return uuid.Nil, false, err
	}
	if run == nil || run.TaskID == nil {
		return uuid.Nil, false, nil
	}
	return *run.TaskID, true, nil
}
