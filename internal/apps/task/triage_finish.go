package task

// What happens when a triage run is over: the batch is settled, the
// built-in intake's watermark is kept level, and people are told about
// the one case where mail was passed over.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/models"
)

// triageFinished settles the batch once its run is over, and keeps the
// legacy watermark level with triage so turning triage off replays
// nothing.
func (a *TaskApp) triageFinished(ctx context.Context, r triageRun, out agenthooks.Outcome) {
	pool := a.svc.pool
	res, err := settleTriagePending(ctx, pool, r.TenantID, r.Subject, r.RunID, out, triageBatchSize)
	if err != nil {
		slog.Error("inbox triage: settling a batch", "tenant_id", r.TenantID, "user_id", r.Subject, "run_id", r.RunID, "error", err)
		return
	}
	if res.PassedOver != 0 {
		slog.Warn("inbox triage: passed over a message no run could finish",
			"tenant_id", r.TenantID, "user_id", r.Subject, "run_id", r.RunID, "attempts", triageMaxFailures)
		a.tellOfPassedOver(ctx, r, res.PassedOver)
	}
	if !res.Moved {
		return // the batch is read again on the next run
	}
	if err := a.levelWatermark(ctx, r.TenantID, r.Subject, res.Newest); err != nil {
		slog.Warn("inbox triage: moving the intake watermark", "tenant_id", r.TenantID, "user_id", r.Subject, "error", err)
	}
}

// levelWatermark moves the built-in intake's watermark to the newest
// mail triage has dealt with. A Date header is whatever the sender wrote:
// one in the future must not carry the watermark past mail that has not
// arrived yet, and an old one must not pull it back.
func (a *TaskApp) levelWatermark(ctx context.Context, tenantID, userID uuid.UUID, newest *time.Time) error {
	pool := a.svc.pool
	in, err := models.GetEmailIntake(ctx, pool, tenantID, userID)
	if err != nil || in == nil {
		return err
	}
	mark := triageWatermark(newest, in.LastScannedAt, time.Now())
	if mark != nil {
		err = models.AdvanceEmailIntakeWatermark(ctx, pool, tenantID, userID, *mark)
	} else {
		err = models.StampEmailIntakeRun(ctx, pool, tenantID, userID)
	}
	if err != nil {
		return err
	}
	if in, err = models.GetEmailIntake(ctx, pool, tenantID, userID); err != nil || in == nil {
		return err
	}
	return setTriageLegacyMark(ctx, pool, tenantID, userID, in.LastScannedAt)
}

// triageWatermark is where the watermark goes: the batch's newest date,
// no later than now, and only if that is ahead of where it already is.
// Nil leaves it where it is.
func triageWatermark(newest, current *time.Time, now time.Time) *time.Time {
	if newest == nil {
		return nil
	}
	mark := *newest
	if mark.After(now) {
		mark = now
	}
	if current != nil && !mark.After(*current) {
		return nil
	}
	return &mark
}

// tellOfPassedOver tells the person which message was skipped (its
// sender and subject, which are theirs to see) and tells admins only
// that one was.
func (a *TaskApp) tellOfPassedOver(ctx context.Context, r triageRun, uid uint32) {
	var from, subject string
	_ = a.svc.pool.QueryRow(ctx, `
		SELECT from_addr, subject FROM app_task_triage_mail
		WHERE tenant_id = $1 AND user_id = $2 AND uid = $3 AND run_id = $4`,
		r.TenantID, r.Subject, int64(uid), r.RunID).Scan(&from, &subject)
	agent := a.svc.userDisplayName(ctx, r.TenantID, r.AgentUserID)
	if agent == "" {
		agent = "Inbox triage"
	}
	subjectUser := r.Subject
	mine := agenthooks.Notice{
		TenantID: r.TenantID, User: &subjectUser,
		Title: "One email was not triaged",
		Body: fmt.Sprintf("%s tried %d times to triage one message in your inbox and could not finish, so it has moved on to the mail after it. "+
			"Nothing was done with this message; have a look at it yourself.\n\nFrom: %q\nSubject: %q\n\n"+
			"(The sender and subject are quoted from the email as it arrived.)",
			agent, triageMaxFailures, briefLine(from), briefLine(subject)),
	}
	theirs := agenthooks.Notice{
		TenantID: r.TenantID,
		Title:    agent + " skipped 1 email",
		Body: fmt.Sprintf("%s could not finish triaging 1 message in %s's inbox after %d tries and moved past it. They have been told which one. "+
			"If this keeps happening, its runs say why: Admin, Agents in the web console.",
			agent, a.personName(ctx, r.TenantID, r.Subject), triageMaxFailures),
	}
	for _, n := range []agenthooks.Notice{mine, theirs} {
		if err := agenthooks.Notify(ctx, n); err != nil {
			slog.Error("inbox triage: telling people about a skipped message", "tenant_id", r.TenantID, "user_id", r.Subject, "error", err)
		}
	}
}

func (a *TaskApp) personName(ctx context.Context, tenantID, userID uuid.UUID) string {
	if name := a.svc.userDisplayName(ctx, tenantID, userID); name != "" {
		return name
	}
	return "one person"
}
