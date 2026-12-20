package cards

// Gate-card creation and per-option revision. CreateGateCard is the
// tools.GateCreator implementation that Registry.Execute calls when a
// PolicyGate tool is invoked without an approval token;
// CreateGateCardForCaller is the same shape for surfaces without a full
// ExecContext (MCP). ReviseDecisionOption is the narrow mutation path the
// chat-revision flow uses on a pending card's option.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// gateSkippedPrompt is the Skip option's prompt on a card whose run waits
// for the answer (ExecContext.GateResumeOnSkip).
const gateSkippedPrompt = "The approver declined this action. Do not retry it; finish the run."

// skipPrompt returns the Skip option's prompt. A run that waits on the
// card (a named agent's) has to hear about a Skip as well as an Approve:
// an option with a prompt and an origin job resumes that job with a
// decision_resolved event. The prompt text itself is never run on that
// path. Every other gate card keeps a silent Skip.
func skipPrompt(ec *tools.ExecContext) string {
	if ec.GateResumeOnSkip {
		return gateSkippedPrompt
	}
	return ""
}

// CreateGateCard implements tools.GateCreator. When Registry.Execute
// intercepts a PolicyGate tool call without an approval token, it
// calls this to mint the decision card the user will approve. The
// card has two options: an Approve option carrying the intercepted
// tool_name + tool_arguments, and a Skip option that cancels.
// OriginJobID/OriginSessionID are stamped from the ExecContext so
// the authoring session resumes on approve. is_gate_artifact is
// explicitly true so ResolveDecision's re-check passes.
//
// Title is auto-generated from tool_name for MVP — the email PR (or
// any future gated-tool PR) can extend this with a per-tool title
// helper, but the default is workable.
func (s *CardService) CreateGateCard(
	ctx context.Context, ec *tools.ExecContext,
	toolName string, toolArguments json.RawMessage,
	preview tools.GateCardPreview,
) (uuid.UUID, string, error) {
	if ec == nil || ec.Tenant == nil || ec.User == nil {
		return uuid.Nil, "", errors.New("gate creation requires tenant + user on ec")
	}
	caller := ec.Caller()
	var originSessionID *uuid.UUID
	if ec.Session != nil {
		sid := ec.Session.ID
		originSessionID = &sid
	}

	title := preview.Title
	if title == "" {
		title = "Kit needs your approval"
	}
	body := preview.Body
	if body == "" {
		body = "Kit drafted the action shown below. Review it and approve to continue, or skip to cancel."
	}
	approveLabel := preview.ApproveLabel
	if approveLabel == "" {
		approveLabel = "Approve"
	}
	skipLabel := preview.SkipLabel
	if skipLabel == "" {
		skipLabel = "Skip"
	}

	in := CardCreateInput{
		Kind:  CardKindDecision,
		Title: title,
		Body:  body,
		Decision: &DecisionCreateInput{
			Priority:            DecisionPriorityHigh,
			RecommendedOptionID: "approve",
			IsGateArtifact:      true,
			BuiltByGate:         true,
			OriginJobID:         ec.TaskID,
			OriginSessionID:     originSessionID,
			Options: []DecisionOption{
				{
					OptionID:      "approve",
					SortOrder:     0,
					Label:         approveLabel,
					ToolName:      toolName,
					ToolArguments: toolArguments,
				},
				{
					OptionID:  "skip",
					SortOrder: 1,
					Label:     skipLabel,
					Prompt:    skipPrompt(ec),
				},
			},
		},
	}

	in.RoleScopes, in.UserScopes = gateScopes(ec, preview)
	in.Private = preview.Private
	card, err := s.CreateDecision(ctx, caller, in)
	if err != nil {
		return uuid.Nil, "", fmt.Errorf("creating gate card: %w", err)
	}
	// Link to the feed root with a hash anchor so the PWA can scroll
	// this specific card into view. The format matches itemKey on the
	// client (source_app:kind:id) so the frontend can match directly.
	cardURL := ""
	if s.baseURL != "" && ec.Tenant.Slug != "" {
		cardURL = fmt.Sprintf("%s/%s/#cards:decision:%s", s.baseURL, ec.Tenant.Slug, card.ID)
	}
	return card.ID, cardURL, nil
}

// gateScopes is who sees a gate card. A tool that prepared its own card
// may name them (tools.GateScopes); otherwise it is the run's
// GateRoleScopes: empty keeps the tenant-wide default, and a named
// agent's run scopes the card to the role that owns its task.
func gateScopes(ec *tools.ExecContext, preview tools.GateCardPreview) ([]string, []uuid.UUID) {
	if len(preview.RoleScopes) > 0 || len(preview.UserScopes) > 0 {
		return preview.RoleScopes, preview.UserScopes
	}
	if len(ec.GateRoleScopes) == 0 && ec.SubjectUserID != nil && ec.Caller().AgentUser {
		// A run about one person (a personal task): the card goes to them.
		return nil, []uuid.UUID{*ec.SubjectUserID}
	}
	return ec.GateRoleScopes, nil
}

// CreateGateCardForCaller is the caller-centric entry point used by
// surfaces that don't have a full tools.ExecContext (notably MCP).
// Fetches the tenant and user models from the caller IDs, builds a
// minimal ExecContext, and delegates to CreateGateCard so the card
// shape stays identical across both paths.
func (s *CardService) CreateGateCardForCaller(
	ctx context.Context, c *services.Caller,
	toolName string, toolArguments json.RawMessage,
	preview tools.GateCardPreview,
) (uuid.UUID, string, error) {
	if c == nil {
		return uuid.Nil, "", errors.New("gate creation requires a caller")
	}
	tenant, err := models.GetTenantByID(ctx, s.pool, c.TenantID)
	if err != nil {
		return uuid.Nil, "", fmt.Errorf("loading tenant: %w", err)
	}
	if tenant == nil {
		return uuid.Nil, "", errors.New("tenant not found")
	}
	user, err := models.GetUserByID(ctx, s.pool, c.TenantID, c.UserID)
	if err != nil {
		return uuid.Nil, "", fmt.Errorf("loading user: %w", err)
	}
	if user == nil {
		return uuid.Nil, "", errors.New("user not found")
	}
	ec := &tools.ExecContext{
		Ctx:    ctx,
		Pool:   s.pool,
		Tenant: tenant,
		User:   user,
	}
	return s.CreateGateCard(ctx, ec, toolName, toolArguments, preview)
}

// ReviseDecisionOption mutates tool_arguments and/or prompt on a single
// option of a pending decision card. Preserves tool_name (immutable
// after creation), label, sort_order, and option_id at the service
// layer — not just in the tool schema. This is the narrow path that the
// chat-revision LLM uses; broader replacement via Update.Options is
// forbidden on pending cards (see Update above).
//
// Either newToolArguments or newPrompt (or both) may be non-nil; a nil
// field means "don't change." Empty values are treated as explicit
// "clear the field."
func (s *CardService) ReviseDecisionOption(
	ctx context.Context, c *services.Caller, cardID uuid.UUID, optionID string,
	newToolArguments *json.RawMessage, newPrompt *string,
) (*DecisionOption, error) {
	// What is on a card is what a person approves. An agent that could
	// rewrite an option could point someone else's approval at its own
	// arguments, or hang a prompt on it that then runs as the approver.
	if c.AgentUser {
		return nil, ErrAgentCannotEdit
	}
	// Visibility / write check. Uses the full Get path so non-admin
	// callers can only revise cards their scopes allow.
	existing, err := s.Get(ctx, c, cardID)
	if err != nil {
		return nil, err
	}
	if existing.Kind != CardKindDecision {
		return nil, fmt.Errorf("card %s is not a decision", cardID)
	}
	if !canWrite(c, existing) {
		return nil, services.ErrForbidden
	}
	// Nothing to update is a no-op that still returns the current state.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	newToolArguments, err = s.reviseOwnCard(ctx, tx, c.TenantID, cardID, optionID, newToolArguments)
	if err != nil {
		return nil, err
	}
	opt, err := reviseDecisionOptionTx(ctx, tx, c.TenantID, cardID, optionID, newToolArguments, newPrompt)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing revise: %w", err)
	}
	return opt, nil
}

// ErrOwnCardRevise is returned when someone tries to change the arguments
// of an option that runs a tool with an approval card of its own.
var ErrOwnCardRevise = errors.New("this card can not be edited")

// ReviseHook re-renders a card for an edit of its tool's arguments: it gets
// the stored arguments and the edited ones, and returns the arguments the card
// will hold (an edit may not drop what the card was built with) and the card's
// title, written from them.
type ReviseHook func(oldArgs, newArgs json.RawMessage) (args json.RawMessage, title string, err error)

// reviseOwnCard handles an edit of the arguments of an option that runs a
// tool which prepares its own card (send_email, grant_delegation...). Such a
// card shows exactly what will run and the approved call must match it, so an
// edit is accepted only for a tool with a ReviseHook, which rebuilds the
// card's text from the new arguments in the same transaction; any other such
// tool refuses. It returns the arguments to store.
func (s *CardService) reviseOwnCard(ctx context.Context, q pgx.Tx, tenantID, cardID uuid.UUID, optionID string, newArgs *json.RawMessage) (*json.RawMessage, error) {
	if newArgs == nil || s.ownCard == nil {
		return newArgs, nil
	}
	opt, err := getDecisionOption(ctx, q, tenantID, cardID, optionID)
	if err != nil {
		return nil, err
	}
	if opt == nil || opt.ToolName == "" || !s.ownCard(opt.ToolName) {
		return newArgs, nil
	}
	hook := s.reviseHooks[opt.ToolName]
	if hook == nil {
		return nil, ErrOwnCardRevise
	}
	args, title, err := hook(opt.ToolArguments, *newArgs)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOwnCardRevise, err)
	}
	if _, err := q.Exec(ctx, `UPDATE app_cards SET title = $3 WHERE tenant_id = $1 AND id = $2`, tenantID, cardID, title); err != nil {
		return nil, fmt.Errorf("rewriting the card's title: %w", err)
	}
	return &args, nil
}
