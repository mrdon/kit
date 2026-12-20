package task

// The two ends of a batch's run: what it is shown when it starts (the
// payload) and what its ending does to the mailbox (Settled).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/email"
)

// mailPayload builds the batch a run starts from: the mail, fenced as
// data. It runs once per fresh run, never on resume. It rechecks that the
// person still wants their mail read, and that this is still the batch in
// flight; either way a run with nothing to do is skipped, not failed, and
// its settling then leaves the cursor where it is.
func (a *TaskApp) mailPayload(ctx context.Context, b agenthooks.Binding, t agenthooks.TaskRef) (string, error) {
	person, batch, err := a.payloadBatch(ctx, b, t)
	if err != nil {
		return "", err
	}
	k := triageKey{TenantID: b.TenantID, BindingID: b.ID, UserID: person}
	skip := func(why string) (string, error) { // only for a batch still in flight
		_ = a.cancelBatchTask(ctx, b.TenantID, t.ID, why)
		return "", &agenthooks.SkipRun{Why: why}
	}
	mb, placed, err := getTriageMailbox(ctx, a.svc.pool, k)
	if err != nil {
		return "", err
	}
	if !placed || mb.PendingBatch == nil || *mb.PendingBatch != batch {
		// Not in flight: a later run on this task (a comment, a
		// reassign) works from the task and its comments, not from mail.
		return "", nil
	}
	if !a.optedIn(ctx, b, person) {
		return skip("The person has turned this off, so their mail was not read.")
	}
	in, err := a.intakeFor(ctx, k)
	if err != nil {
		return "", err
	}
	got, err := email.FetchAfterUID(ctx, a.svc.pool, a.enc, k.TenantID, k.UserID, triageInbox, mb.LastUID, mb.batchLimit())
	if err != nil {
		return "", fmt.Errorf("reading the mailbox: %w", err)
	}
	if got.UIDValidity != mb.UIDValidity {
		if err := a.triageRenumbered(ctx, k, in); err != nil {
			return "", err
		}
		return skip("The mail server renumbered this mailbox. The next poll picks up from the mail since the last read.")
	}
	fresh, err := a.batchMail(ctx, k, batch, got)
	if err != nil {
		return "", err
	}
	if len(fresh) == 0 {
		return skip("The mail in this batch is no longer in the mailbox.")
	}
	if err := markTriageShown(ctx, a.svc.pool, k, batch); err != nil {
		return "", err
	}
	return a.triageBrief(ctx, k, in, fresh, len(got.Mails)-len(fresh), got.More), nil
}

// payloadBatch is the person and batch a task stands for, read off the
// task's own subject and key.
func (a *TaskApp) payloadBatch(ctx context.Context, b agenthooks.Binding, t agenthooks.TaskRef) (person, batch uuid.UUID, err error) {
	if t.Subject == nil {
		return uuid.Nil, uuid.Nil, errors.New("a mail task has no person")
	}
	key, err := a.svc.taskDedupKey(ctx, b.TenantID, t.ID)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	binding, batch, ok := parseBatchDedupKey(key)
	if !ok || binding != b.ID {
		return uuid.Nil, uuid.Nil, errors.New("this task is not a batch of this binding")
	}
	return *t.Subject, batch, nil
}

// batchMail keeps the messages of got that were claimed for the batch.
func (a *TaskApp) batchMail(ctx context.Context, k triageKey, batch uuid.UUID, got *email.Batch) ([]email.Mail, error) {
	rows, err := a.svc.pool.Query(ctx, `
		SELECT uid FROM app_task_triage_mail
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND batch_id = $4 AND uid_validity = $5`,
		k.TenantID, k.BindingID, k.UserID, batch, int64(got.UIDValidity))
	if err != nil {
		return nil, fmt.Errorf("listing the batch: %w", err)
	}
	defer rows.Close()
	claimed := map[uint32]bool{}
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, fmt.Errorf("listing the batch: %w", err)
		}
		claimed[uint32(uid)] = true
	}
	var out []email.Mail
	for _, m := range got.Mails {
		if claimed[m.UID] {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

// optedIn reports whether the person has switched the binding on. Read
// straight from the table, as the task app does not import the agents app.
func (a *TaskApp) optedIn(ctx context.Context, b agenthooks.Binding, person uuid.UUID) bool {
	var on bool
	err := a.svc.pool.QueryRow(ctx, `
		SELECT enabled FROM trigger_optins WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3`,
		b.TenantID, b.ID, person).Scan(&on)
	return err == nil && on
}

// mailSettled is told how a run on a batch's task ended. It moves the
// cursor past a finished batch, halves one that was too big, passes over
// one message that failed alone three times, and keeps a batch whose run
// never had a fair try (the API was down, the budget was spent) in flight
// so the same task is worked again. The batch is found by the task's own
// key, so a run on an old task cannot settle a newer batch.
func (a *TaskApp) mailSettled(ctx context.Context, b agenthooks.Binding, t agenthooks.TaskRef, out agenthooks.Outcome) {
	if t.Subject == nil {
		return
	}
	key, err := a.svc.taskDedupKey(ctx, b.TenantID, t.ID)
	if err != nil {
		slog.Error("email.new_mail: reading a settled task's key", "task_id", t.ID, "error", err)
		return
	}
	binding, batch, ok := parseBatchDedupKey(key)
	if !ok || binding != b.ID {
		return
	}
	k := triageKey{TenantID: b.TenantID, BindingID: b.ID, UserID: *t.Subject}
	res, err := settleTriagePending(ctx, a.svc.pool, k, batch, out, triageBatchSize, true)
	a.afterSettle(ctx, k, b.AgentUserID, batch, res, err, a.ownsHandoff(ctx, k))
}

// ownsHandoff reports whether this binding keeps the built-in intake's
// watermark level for the person: the oldest binding of the kind that is
// on, not refused and has an agent that can work, and that they are opted
// in to (the same test the built-in intake stands down for), or this one
// when there is none. One owner
// keeps the watermark from being pulled ahead of mail another binding has
// not yet handled.
func (a *TaskApp) ownsHandoff(ctx context.Context, k triageKey) bool {
	var owner uuid.UUID
	err := a.svc.pool.QueryRow(ctx, `
		SELECT b.id FROM trigger_bindings b
		JOIN trigger_optins o ON o.tenant_id = b.tenant_id AND o.binding_id = b.id
		JOIN agent_profiles p ON p.tenant_id = b.tenant_id AND p.user_id = b.agent_user_id
		WHERE b.tenant_id = $1 AND b.kind = $2 AND b.enabled AND b.status <> 'refused'
		  AND o.user_id = $3 AND o.enabled AND p.enabled AND p.deleted_at IS NULL
		ORDER BY b.created_at, b.id LIMIT 1`, k.TenantID, TriggerEmailNewMail, k.UserID).Scan(&owner)
	return err != nil || owner == k.BindingID // no enabled binding: this one hands over
}

// openBatchTasks lists this binding's earlier batch tasks for the person
// that nothing is working and that failed: not closed, no live run, and
// the last run (if any) did not complete. A task whose run completed and
// is waiting on the person (blocked with a question) is theirs to answer
// and is left alone.
func (a *TaskApp) openBatchTasks(ctx context.Context, k triageKey) ([]uuid.UUID, error) {
	rows, err := a.svc.pool.Query(ctx, `
		SELECT id FROM app_tasks
		WHERE tenant_id = $1 AND trigger_binding_id = $2 AND on_behalf_of = $3
		  AND dedup_key LIKE $4 AND status NOT IN ('done', 'cancelled')
		  AND NOT EXISTS (SELECT 1 FROM agent_runs r WHERE r.tenant_id = app_tasks.tenant_id AND r.task_id = app_tasks.id
		                  AND r.status IN ('queued', 'running', 'waiting_decision'))
		  AND COALESCE((SELECT r.status FROM agent_runs r WHERE r.tenant_id = app_tasks.tenant_id AND r.task_id = app_tasks.id
		                ORDER BY r.created_at DESC, r.id DESC LIMIT 1), 'none') <> 'completed'`,
		k.TenantID, k.BindingID, k.UserID, "trigger:"+k.BindingID.String()+":"+batchKeyPrefix+"%")
	if err != nil {
		return nil, fmt.Errorf("listing earlier batch tasks: %w", err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("listing earlier batch tasks: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// cancelBatchTask cancels a batch's task, if it is still open, saying why.
// Kit does this itself: the task is Kit's bookkeeping for the mail, not
// work anyone is to finish.
func (a *TaskApp) cancelBatchTask(ctx context.Context, tenantID, taskID uuid.UUID, why string) error {
	t, err := a.svc.GetUnscoped(ctx, tenantID, taskID)
	if err != nil || isClosed(t.Status) {
		return err
	}
	cancelled := "cancelled"
	if err := updateTask(ctx, a.svc.pool, tenantID, taskID, TaskUpdates{Status: &cancelled}); err != nil {
		return err
	}
	return appendEvent(ctx, a.svc.pool, tenantID, taskID, nil, "comment", "Cancelled by Kit: "+why, "", "")
}
