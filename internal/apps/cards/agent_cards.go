package cards

// Cards filed by a named agent's run (internal/apps/agents). Two kinds
// reach here. A gate card is filed by the registry when the run calls a
// tool that leaves Kit; it carries the run's job and session, and
// answering it resumes that run. A drafted card is one the agent made
// itself with create_decision; it carries only the job, never resumes
// anything, and its answer goes back to the task as a comment.

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// ErrAgentCannotEdit is returned when a named agent tries to change a
// decision card. Like resolving, editing what a person is about to approve
// is not something an agent may do, to its own cards or anyone else's.
var ErrAgentCannotEdit = errors.New("agents can't change decision cards")

// errAgentOutsideRun refuses an agent creating a card anywhere but in a
// run: only a run knows which task, and so which role, the card is for.
var errAgentOutsideRun = errors.New("an agent can only create cards while it is working a task")

// AgentCardAnswer is a person's answer to a card an agent drafted.
type AgentCardAnswer struct {
	JobID       uuid.UUID
	CardTitle   string
	OptionID    string
	OptionLabel string
	// ToolName and ToolResult are set when the option ran a tool.
	ToolName   string
	ToolResult string
}

// AgentAnswerHook is told when a drafted card is answered. c is the person
// who answered. Best effort: it has no error to return because the card is
// already resolved.
type AgentAnswerHook func(ctx context.Context, c *services.Caller, a AgentCardAnswer)

// SetAgentAnswerHook installs the hook. The agents app calls it at Init;
// it is a hook rather than an import because agents imports cards.
func SetAgentAnswerHook(h AgentAnswerHook) {
	if instance != nil && instance.svc != nil {
		instance.svc.agentAnswer = h
	}
}

// agentJob returns the agent_task job a card came from, or nil when the
// card has no origin job or it belongs to something else.
func (s *CardService) agentJob(ctx context.Context, tenantID uuid.UUID, card *Card) *models.Job {
	if card == nil || card.Decision == nil || card.Decision.OriginJobID == nil {
		return nil
	}
	job, err := models.GetJob(ctx, s.pool, tenantID, *card.Decision.OriginJobID)
	if err != nil || job == nil || job.JobType != models.JobTypeAgentTask {
		return nil
	}
	return job
}

// draftedByAgent reports whether card is one an agent drafted (as opposed
// to a gate card its run is waiting on), and returns the job if so.
func (s *CardService) draftedByAgent(ctx context.Context, tenantID uuid.UUID, card *Card) *uuid.UUID {
	job := s.agentJob(ctx, tenantID, card)
	if job == nil || card.Decision.OriginSessionID != nil {
		return nil
	}
	return &job.ID
}

// tellAgentTask passes the answer to a drafted card back to the agents
// app. Called after the resolve has committed.
func (s *CardService) tellAgentTask(ctx context.Context, c *services.Caller, jobID *uuid.UUID, card *Card, opt *DecisionOption, toolResult string) {
	if jobID == nil || s.agentAnswer == nil {
		return
	}
	s.agentAnswer(ctx, c, AgentCardAnswer{
		JobID:       *jobID,
		CardTitle:   card.Title,
		OptionID:    opt.OptionID,
		OptionLabel: opt.Label,
		ToolName:    opt.ToolName,
		ToolResult:  truncateForReplay(toolResult, 2048),
	})
}

// agentCardInput bends a card an agent is creating to the rules for agent
// cards and returns who it goes to. The model's own role_scopes are
// ignored: the card goes to the role that owns the task the run is
// working, exactly like a gate card, so the people who own the work are
// the ones asked. A scheduled run about one person has no such role, and
// what it read is that person's: its cards go to them alone. An option may
// only call a tool the run would itself need approval for; anything else
// the agent can either do directly or may not do at all.
func agentCardInput(ec *tools.ExecContext, options []DecisionOption) (roles []string, users []uuid.UUID, err error) {
	switch {
	case len(ec.GateRoleScopes) > 0:
		roles = ec.GateRoleScopes
	case ec.SubjectUserID != nil:
		users = []uuid.UUID{*ec.SubjectUserID}
	default:
		return nil, nil, errAgentOutsideRun
	}
	for _, o := range options {
		if o.ToolName != "" && !ec.JobPolicy.ForcesGate(o.ToolName) {
			return nil, nil, fmt.Errorf("option %q calls %q, which you have not been granted as a tool that needs approval; an option can only call one of those", o.OptionID, o.ToolName)
		}
	}
	return roles, users, nil
}

// fixedDraftOptions replaces the choices a model wrote on a decision card
// with the ones fixed by the app whose code opened the run's task, when
// there is such an app. That app acts on the answer in code (approving a
// promo draft marks the promo item done), so which choice means what must
// not depend on a label the model made up.
//
// When the lookup fails the card is not created at all: falling back to
// the model's choices is the one thing this must never do.
func fixedDraftOptions(ec *tools.ExecContext, inp *createDecisionInput) error {
	if ec.TaskID == nil || ec.Tenant == nil {
		return nil
	}
	fixed, err := agenthooks.DraftOptions(ec.Ctx, ec.Tenant.ID, *ec.TaskID)
	if err != nil {
		return fmt.Errorf("could not check which choices this card must offer, so it was not created: %w", err)
	}
	if len(fixed) == 0 {
		return nil
	}
	inp.Options = make([]DecisionOption, 0, len(fixed))
	for i, o := range fixed {
		inp.Options = append(inp.Options, DecisionOption{OptionID: o.ID, Label: o.Label, SortOrder: i})
	}
	inp.RecommendedOptionID = ""
	return nil
}

// refuseUnscopedAgentCard stops an agent creating a card with no scope,
// which would be tenant-wide. The tool handler always sets the task's
// role or the run's subject; this is the service-level backstop.
func refuseUnscopedAgentCard(c *services.Caller, in CardCreateInput) error {
	if c.AgentUser && len(in.RoleScopes) == 0 && len(in.UserScopes) == 0 {
		return errors.New("a card created by an agent must be scoped to a role or to the person its run is about")
	}
	return nil
}
