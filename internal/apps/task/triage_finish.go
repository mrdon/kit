package task

// What happens when a triage run is over: the batch is settled, the
// built-in intake's watermark is kept level, and people are told about
// the one case where mail was passed over.

import (
	"context"
	"errors"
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
	res, err := settleTriagePending(ctx, a.svc.pool, legacyKey(r), r.RunID, out, triageBatchSize, false)
	a.afterSettle(ctx, legacyKey(r), r.AgentUserID, r.RunID, res, err, true)
}

// afterSettle does what follows settling a batch: say so when a message
// was passed over, and (levelling) keep the built-in intake's watermark
// level with what triage has dealt with.
func (a *TaskApp) afterSettle(ctx context.Context, k triageKey, agent, batch uuid.UUID, res settledBatch, err error, levelling bool) {
	if err != nil {
		slog.Error("inbox triage: settling a batch", "tenant_id", k.TenantID, "user_id", k.UserID, "binding_id", k.BindingID, "batch_id", batch, "error", err)
		return
	}
	if res.PassedOver != 0 {
		slog.Warn("inbox triage: passed over a message no run could finish",
			"tenant_id", k.TenantID, "user_id", k.UserID, "batch_id", batch, "attempts", triageMaxFailures)
		a.tellOfPassedOver(ctx, k, agent, batch, res.PassedOver)
	}
	if !res.Moved || !levelling {
		return // the batch is read again on the next run
	}
	if err := a.levelWatermark(ctx, k, res.Newest); err != nil {
		slog.Warn("inbox triage: moving the intake watermark", "tenant_id", k.TenantID, "user_id", k.UserID, "error", err)
	}
}

// levelWatermark moves the built-in intake's watermark to the newest
// mail triage has dealt with. A Date header is whatever the sender wrote:
// one in the future must not carry the watermark past mail that has not
// arrived yet, and an old one must not pull it back.
func (a *TaskApp) levelWatermark(ctx context.Context, k triageKey, newest *time.Time) error {
	pool := a.svc.pool
	tenantID, userID := k.TenantID, k.UserID
	in, err := models.GetEmailIntake(ctx, pool, tenantID, userID)
	if errors.Is(err, models.ErrEmailIntakeNotFound) {
		// A person who reads their mail through a trigger and has never
		// set up the built-in intake still needs somewhere to keep the
		// place: a switched-off row, so turning the built-in intake on
		// later starts from here and not from a week ago.
		in, err = models.UpsertEmailIntake(ctx, pool, tenantID, userID, false, defaultIntakeSchedule, "")
	}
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
	return setTriageLegacyMark(ctx, pool, k, in.LastScannedAt)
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
