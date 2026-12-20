package agents

// Reading runs back. Admins manage agents, so they see every run; but a
// run with a subject read that one person's own data (their mailbox), and
// being an admin does not make that theirs to read. So such a run's
// transcript opens only for its subject, on both tool surfaces.

import (
	"context"
	"errors"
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

// RunFilter narrows a run listing.
type RunFilter struct {
	// Agent is a name or id; empty for every agent.
	Agent string
	// TaskID keeps only the runs on one task.
	TaskID *uuid.UUID
	Limit  int
}

// ListRuns returns recent runs, optionally for one agent. An admin sees
// them all; anyone else sees the runs that were about them.
func (s *AgentService) ListRuns(ctx context.Context, c *services.Caller, agentRef string, limit int) ([]Run, error) {
	return s.ListRunsFiltered(ctx, c, RunFilter{Agent: agentRef, Limit: limit})
}

// ListRunsFiltered is ListRuns with every filter. What a caller may see
// is the same: an admin every run, anyone else the runs about them. The
// summary of a run about a person is left out for everyone but that
// person (hideFromOthers).
func (s *AgentService) ListRunsFiltered(ctx context.Context, c *services.Caller, f RunFilter) ([]Run, error) {
	if c == nil || c.AgentUser || c.UserID == uuid.Nil {
		return nil, services.ErrForbidden
	}
	if f.Limit < 1 || f.Limit > 100 {
		f.Limit = 20
	}
	var agentID *uuid.UUID
	if f.Agent != "" {
		// Deleted agents keep their runs; allow looking them up by id.
		if id, err := uuid.Parse(f.Agent); err == nil {
			agentID = &id
		} else {
			a, err := s.resolve(ctx, c.TenantID, f.Agent)
			if err != nil {
				return nil, err
			}
			agentID = &a.UserID
		}
	}
	var subject *uuid.UUID
	if requireAdmin(c) != nil {
		subject = &c.UserID
	} else if agentID != nil {
		// An id that names no agent of this workspace, deleted ones
		// included, is not found rather than an empty list.
		if a, err := getAgent(ctx, s.pool, c.TenantID, *agentID); err != nil || a == nil {
			return nil, errors.Join(err, ErrAgentNotFound)
		}
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+runColumns+` FROM agent_runs
		 WHERE tenant_id = $1 AND ($2::uuid IS NULL OR on_behalf_of = $2)
		   AND ($3::uuid IS NULL OR agent_user_id = $3) AND ($4::uuid IS NULL OR task_id = $4)
		 ORDER BY created_at DESC LIMIT $5`, c.TenantID, subject, agentID, f.TaskID, f.Limit)
	if err != nil {
		return nil, fmt.Errorf("listing agent runs: %w", err)
	}
	runs, err := collectRuns(rows)
	if err != nil {
		return nil, err
	}
	for i := range runs {
		hideFromOthers(c, &runs[i])
	}
	return runs, nil
}

// SubjectSummaryWithheld stands in for the summary of a run about a
// person when anyone else reads the run.
const SubjectSummaryWithheld = ""

// hideFromOthers blanks what a run about one person wrote for anyone who
// is not that person. The summary is the model's own account of what it
// read (whose mail, about what), so it is the subject's like the
// transcript is. Status, cost, tokens and the error stay: an admin needs
// those to run the agent.
func hideFromOthers(c *services.Caller, r *Run) {
	if r.OnBehalfOf != nil && !isRunSubject(c, r) {
		r.Summary = SubjectSummaryWithheld
	}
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
	hideFromOthers(c, run)
	if run.SessionID == nil || !mayReadTranscript(c, run) {
		return run, nil, nil
	}
	events, err := models.GetSessionEvents(ctx, s.pool, c.TenantID, *run.SessionID)
	if err != nil {
		return nil, nil, fmt.Errorf("loading run transcript: %w", err)
	}
	return run, events, nil
}
