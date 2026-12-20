package agents

// Reading runs back. Admins manage agents, so they see every run; but a
// run with a subject read that one person's own data (their mailbox), and
// being an admin does not make that theirs to read. So such a run's
// transcript opens only for its subject, on both tool surfaces.

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// readsRuns names the two tools that read runs back.
func readsRuns(tool string) bool { return tool == "list_agent_runs" || tool == "get_agent_run" }

// isRunSubject reports whether c is the person a run was about.
func isRunSubject(c *services.Caller, r *Run) bool {
	return c != nil && !c.AgentUser && c.UserID != uuid.Nil &&
		r.OnBehalfOf != nil && *r.OnBehalfOf == c.UserID
}

// mayReadTranscript reports whether c may read a run's transcript: the
// subject of a run that has one, and an admin for a run that has none.
func mayReadTranscript(c *services.Caller, r *Run) bool {
	if r.OnBehalfOf != nil {
		return isRunSubject(c, r)
	}
	return requireAdmin(c) == nil
}

// ListRuns returns recent runs, optionally for one agent. An admin sees
// them all; anyone else sees the runs that were about them.
func (s *AgentService) ListRuns(ctx context.Context, c *services.Caller, agentRef string, limit int) ([]Run, error) {
	if c == nil || c.AgentUser || c.UserID == uuid.Nil {
		return nil, services.ErrForbidden
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	var agentID *uuid.UUID
	if agentRef != "" {
		// Deleted agents keep their runs; allow looking them up by id.
		if id, err := uuid.Parse(agentRef); err == nil {
			agentID = &id
		} else {
			a, err := s.resolve(ctx, c.TenantID, agentRef)
			if err != nil {
				return nil, err
			}
			agentID = &a.UserID
		}
	}
	if requireAdmin(c) == nil {
		return listRuns(ctx, s.pool, c.TenantID, agentID, limit)
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+runColumns+` FROM agent_runs
		 WHERE tenant_id = $1 AND on_behalf_of = $2 AND ($3::uuid IS NULL OR agent_user_id = $3)
		 ORDER BY created_at DESC LIMIT $4`, c.TenantID, c.UserID, agentID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing own agent runs: %w", err)
	}
	return collectRuns(rows)
}

// GetRun returns one run, and its transcript when the caller may read it
// (mayReadTranscript). Admins can open any run; anyone else only a run
// about themself, and a run they may not open is reported as not found.
func (s *AgentService) GetRun(ctx context.Context, c *services.Caller, runID uuid.UUID) (*Run, []models.SessionEvent, error) {
	if c == nil || c.AgentUser {
		return nil, nil, services.ErrForbidden
	}
	run, err := getRun(ctx, s.pool, c.TenantID, runID)
	if err != nil {
		return nil, nil, err
	}
	if run == nil || (requireAdmin(c) != nil && !isRunSubject(c, run)) {
		return nil, nil, services.ErrNotFound
	}
	if run.SessionID == nil || !mayReadTranscript(c, run) {
		return run, nil, nil
	}
	events, err := models.GetSessionEvents(ctx, s.pool, c.TenantID, *run.SessionID)
	if err != nil {
		return nil, nil, fmt.Errorf("loading run transcript: %w", err)
	}
	return run, events, nil
}
