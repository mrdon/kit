package task

// What happens when a triage run is over: the batch is settled and people
// are told about the one case where mail was passed over.

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
)

// afterSettle does what follows settling a batch: say so when a message
// was passed over, and note how far the person's mail has been dealt with.
func (a *TaskApp) afterSettle(ctx context.Context, k triageKey, agent, batch uuid.UUID, res settledBatch, err error) {
	if err != nil {
		slog.Error("inbox triage: settling a batch", "tenant_id", k.TenantID, "user_id", k.UserID, "binding_id", k.BindingID, "batch_id", batch, "error", err)
		return
	}
	if res.PassedOver != 0 {
		slog.Warn("inbox triage: passed over a message no run could finish",
			"tenant_id", k.TenantID, "user_id", k.UserID, "batch_id", batch, "attempts", triageMaxFailures)
		a.tellOfPassedOver(ctx, k, agent, batch, res.PassedOver)
	}
	if !res.Moved {
		return // the batch is read again on the next run
	}
	if err := advanceReadThrough(ctx, a.svc.pool, k, res.Newest); err != nil {
		slog.Warn("inbox triage: noting how far the mail was read", "tenant_id", k.TenantID, "user_id", k.UserID, "error", err)
	}
}

// tellOfPassedOver tells the person which message was skipped (its
// sender and subject, which are theirs to see) and tells admins only
// that one was.
func (a *TaskApp) tellOfPassedOver(ctx context.Context, k triageKey, agentID, batch uuid.UUID, uid uint32) {
	var from, subject string
	_ = a.svc.pool.QueryRow(ctx, `
		SELECT from_addr, subject FROM app_task_triage_mail
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND uid = $4 AND batch_id = $5`,
		k.TenantID, k.BindingID, k.UserID, int64(uid), batch).Scan(&from, &subject)
	agent := a.svc.userDisplayName(ctx, k.TenantID, agentID)
	if agent == "" {
		agent = "Inbox triage"
	}
	subjectUser := k.UserID
	mine := agenthooks.Notice{
		TenantID: k.TenantID, User: &subjectUser,
		Title: "One email was not triaged",
		Body: fmt.Sprintf("%s tried %d times to triage one message in your inbox and could not finish, so it has moved on to the mail after it. "+
			"Nothing was done with this message; have a look at it yourself.\n\nFrom: %q\nSubject: %q\n\n"+
			"(The sender and subject are quoted from the email as it arrived.)",
			agent, triageMaxFailures, briefLine(from), briefLine(subject)),
	}
	theirs := agenthooks.Notice{
		TenantID: k.TenantID,
		Title:    agent + " skipped 1 email",
		Body: fmt.Sprintf("%s could not finish triaging 1 message in %s's inbox after %d tries and moved past it. They have been told which one. "+
			"If this keeps happening, its runs say why: Admin, Agents in the web console.",
			agent, a.personName(ctx, k.TenantID, k.UserID), triageMaxFailures),
	}
	for _, n := range []agenthooks.Notice{mine, theirs} {
		if err := agenthooks.Notify(ctx, n); err != nil {
			slog.Error("inbox triage: telling people about a skipped message", "tenant_id", k.TenantID, "user_id", k.UserID, "error", err)
		}
	}
}

func (a *TaskApp) personName(ctx context.Context, tenantID, userID uuid.UUID) string {
	if name := a.svc.userDisplayName(ctx, tenantID, userID); name != "" {
		return name
	}
	return "one person"
}
