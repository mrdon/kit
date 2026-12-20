package agents

// Delegations in a run (docs/agents.md, "Delegations"): a person lets a
// named agent act for them on their own data. A run about a person whose
// agent holds a delegation from them is a delegated run: it may hold tools
// that leave Kit, every call of which is gated, and every card it files goes
// to that person alone.

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/delegations"
	"github.com/mrdon/kit/internal/models"
)

// delegatedRun reports whether the run is about a person who has
// delegated something to its agent.
func (a *AgentsApp) delegatedRun(ctx context.Context, rc *runCtx) (bool, error) {
	if rc.run.OnBehalfOf == nil {
		return false, nil
	}
	return delegations.HasAny(ctx, a.pool, rc.tenant.ID, *rc.run.OnBehalfOf, rc.agent.UserID)
}

// subjectToolGuard is the tool policy of a run about one person. A
// delegated run may hold external tools, each forced through a card. Any
// other subject run is unchanged: the untrusted-input guard still keeps
// mail intake runs from holding an external tool at all.
func (a *AgentsApp) subjectToolGuard(ctx context.Context, rc *runCtx, p *models.Policy) (*models.Policy, bool, error) {
	if rc.run.OnBehalfOf == nil {
		return p, false, nil
	}
	delegated, err := a.delegatedRun(ctx, rc)
	if err != nil {
		return nil, false, fmt.Errorf("checking the person's delegation: %w", err)
	}
	if delegated {
		return forceGateOutbound(p), true, nil
	}
	return p, false, nil
}

// onDelegationRevoked cancels what an agent had waiting on a permission
// the person just took back: for mail.send, its send cards for that person,
// and the runs waiting on them.
func onDelegationRevoked(ctx context.Context, tenantID, userID, agentID uuid.UUID, permission string) {
	if permission != delegations.MailSend || instance == nil {
		return
	}
	if err := instance.svc.withdrawForSubject(ctx, tenantID, agentID, userID, "send_email"); err != nil {
		slog.Error("cancelling an agent's sends after a revoke", "tenant_id", tenantID, "agent_id", agentID, "error", err)
	}
}

// withdrawForSubject cancels the agent's pending cards calling tool, in
// runs about this person, and ends the runs that were waiting on them.
func (s *AgentService) withdrawForSubject(ctx context.Context, tenantID, agentID, subject uuid.UUID, tool string) error {
	rows, err := s.pool.Query(ctx, `
		SELECT job_id FROM agent_runs
		WHERE tenant_id = $1 AND agent_user_id = $2 AND on_behalf_of = $3 AND job_id IS NOT NULL`,
		tenantID, agentID, subject)
	if err != nil {
		return fmt.Errorf("listing runs about the person: %w", err)
	}
	var jobs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("scanning a job: %w", err)
		}
		jobs = append(jobs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	lost, _, err := cards.CancelPendingForJobs(ctx, tenantID, jobs, tool)
	if err != nil {
		return err
	}
	live, err := liveRunsForAgent(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return err
	}
	for i := range live {
		r := &live[i]
		if r.OnBehalfOf == nil || *r.OnBehalfOf != subject || r.JobID == nil || !slices.Contains(lost, *r.JobID) {
			continue
		}
		if _, err := s.endWithNote(ctx, r, StatusFailed, "", "the person took back permission to send",
			"The person took back this agent's permission to send email, so the send waiting for approval was cancelled.",
			"Send permission taken back"); err != nil {
			return err
		}
	}
	return nil
}
