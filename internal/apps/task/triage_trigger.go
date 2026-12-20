package task

// The email.new_mail trigger kind: every 15 minutes, for each binding and
// each person opted in to it, look for mail the binding has not yet been
// shown and open one personal task for the batch. It carries every
// guarantee the schedule path had (triage.go), per binding:
//
//   - the place in the mailbox is a UID cursor that only a settled batch
//     moves (triage_batch.go), so nothing is lost;
//   - a Message-ID is claimed once per binding and mailbox (triage_claim.go),
//     so nothing is shown twice;
//   - a batch the run could not finish is halved, and one message that
//     fails three times alone is passed over, with the person told;
//   - one batch is in flight per binding and person. While it is, the poll
//     opens nothing new: it asks for the same task again, which wakes it if
//     its run died.
//
// What the model reads is built when its run starts (triage_payload.go),
// not here: the task holds only ids.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/email"
)

// TriggerEmailNewMail is the trigger kind's name.
const TriggerEmailNewMail = "email.new_mail"

// batchKeyPrefix starts the dedup key of a batch's task. The poll hands it
// to Open, which puts "trigger:<binding>:" in front.
const batchKeyPrefix = "mail:"

func batchDedupKey(batch uuid.UUID) string { return batchKeyPrefix + batch.String() }

// parseBatchDedupKey reads the binding and batch off a task's full dedup
// key. ok is false for any other task.
func parseBatchDedupKey(key string) (binding, batch uuid.UUID, ok bool) {
	rest, found := strings.CutPrefix(key, "trigger:")
	if !found {
		return uuid.Nil, uuid.Nil, false
	}
	bs, tail, found := strings.Cut(rest, ":")
	if !found {
		return uuid.Nil, uuid.Nil, false
	}
	idStr, found := strings.CutPrefix(tail, batchKeyPrefix)
	if !found {
		return uuid.Nil, uuid.Nil, false
	}
	binding, err1 := uuid.Parse(bs)
	batch, err2 := uuid.Parse(idStr)
	if err1 != nil || err2 != nil {
		return uuid.Nil, uuid.Nil, false
	}
	return binding, batch, true
}

func (a *TaskApp) registerEmailTrigger() {
	err := agenthooks.RegisterTriggerKind(agenthooks.TriggerKind{
		Name: TriggerEmailNewMail,
		Description: "New mail in each opted-in person's inbox. Opens one task per batch, about that person, for the agent to triage. " +
			"Each person turns it on for themselves (Tasks settings, or set_trigger_optin).",
		UntrustedInput: true,
		SetsSubject:    true,
		Personal:       true,
		Poll:           a.pollMail,
		Payload:        a.mailPayload,
		Settled:        a.mailSettled,
		Deleted:        a.mailDeleted,
	})
	if err != nil && !errors.Is(err, agenthooks.ErrKindRegistered) {
		slog.Error("registering the email.new_mail trigger kind", "error", err)
	}
}

// pollMail is one poll of one binding: each opted-in person's mailbox in
// turn. One mailbox's trouble does not stop the rest; it is reported once
// all have been tried.
func (a *TaskApp) pollMail(ctx context.Context, in agenthooks.PollInput) error {
	if a.svc == nil || !apps.IsEnabled(ctx, in.Binding.TenantID, a.Name()) {
		return nil
	}
	if a.enc == nil {
		return errors.New("mailbox credentials are not available")
	}
	a.dropOptedOut(ctx, in)
	var errs []error
	for _, person := range a.pollOrder(ctx, in) {
		if err := a.pollPerson(ctx, in, person); err != nil {
			slog.Warn("email.new_mail: polling a mailbox", "tenant_id", in.Binding.TenantID, "binding_id", in.Binding.ID, "user_id", person, "error", err)
			errs = append(errs, fmt.Errorf("a mailbox: %w", err))
		}
	}
	return errors.Join(errs...)
}

// pollOrder is who is polled this time: a mailbox that keeps failing to
// open is tried again only now and then and goes to the back, so it never
// holds a place ahead of mailboxes that work; the number polled at once is
// bounded.
func (a *TaskApp) pollOrder(ctx context.Context, in agenthooks.PollInput) []uuid.UUID {
	var out, retry []uuid.UUID
	now := time.Now()
	for _, p := range in.People {
		mb, _, err := getTriageMailbox(ctx, a.svc.pool, triageKey{in.Binding.TenantID, in.Binding.ID, p})
		switch {
		case err != nil || mb.FetchFailures < triageMaxFailures:
			out = append(out, p)
		case mb.FetchFailedAt == nil || now.Sub(*mb.FetchFailedAt) >= triageMailboxBackoff:
			retry = append(retry, p)
		}
	}
	return append(out, retry...)[:min(len(out)+len(retry), triageMaxPeople)]
}

// pollPerson looks at one person's mailbox for one binding.
func (a *TaskApp) pollPerson(ctx context.Context, in agenthooks.PollInput, person uuid.UUID) error {
	k := triageKey{TenantID: in.Binding.TenantID, BindingID: in.Binding.ID, UserID: person}
	mb, _, err := getTriageMailbox(ctx, a.svc.pool, k)
	if err != nil {
		return err
	}
	if mb.PendingBatch != nil {
		if again, err := a.carryOn(ctx, in, k, *mb.PendingBatch, mb.PendingCount); err != nil || !again {
			return err
		}
	}
	batch, err := a.readNewMail(ctx, k)
	if err != nil {
		return a.mailboxFailed(ctx, k, err)
	}
	if err := clearFetchFailure(ctx, a.svc.pool, k); err != nil || batch == nil {
		return err
	}
	return a.openBatch(ctx, in, k, batch)
}

// readNewMail returns the next batch of the mailbox after the binding's
// place, or nil when there is nothing new (or the server renumbered the
// folder, which re-places it and reads on the next poll).
func (a *TaskApp) readNewMail(ctx context.Context, k triageKey) (*email.Batch, error) {
	mb, err := a.triagePlace(ctx, k)
	if err != nil {
		return nil, err
	}
	batch, err := email.FetchAfterUID(ctx, a.svc.pool, a.enc, k.TenantID, k.UserID, triageInbox, mb.LastUID, mb.batchLimit())
	if err != nil {
		return nil, fmt.Errorf("reading the mailbox: %w", err)
	}
	if batch.UIDValidity != mb.UIDValidity {
		return nil, a.triageRenumbered(ctx, k)
	}
	if len(batch.Mails) == 0 {
		return nil, nil //nolint:nilnil // nothing new is not an error
	}
	return batch, nil
}

// mailboxFailed is what a mailbox that would not be read does to the
// poll: a person with no mailbox connected is not an error, one that
// would not open is noted for the backoff.
func (a *TaskApp) mailboxFailed(ctx context.Context, k triageKey, err error) error {
	if errors.Is(err, email.ErrNotConfigured) {
		return nil
	}
	if nerr := noteFetchFailure(ctx, a.svc.pool, k); nerr != nil {
		slog.Warn("email.new_mail: noting a mailbox that would not open", "error", nerr)
	}
	return err
}

// openBatch claims a batch for the binding and opens its task. The batch
// is recorded in flight before the task exists: a crash between the two
// leaves a batch the next poll opens the task for, and mail that was
// claimed is claimed under a batch the cursor has not passed.
func (a *TaskApp) openBatch(ctx context.Context, in agenthooks.PollInput, k triageKey, batch *email.Batch) error {
	id := uuid.New()
	fresh, last, newest, err := a.claimBatch(ctx, k, in.Binding.AgentUserID, id, batch)
	if err != nil {
		return err
	}
	if len(fresh) == 0 {
		return advanceTriageMailbox(ctx, a.svc.pool, k, last) // every message was another copy of mail already handled
	}
	if err := a.supersedeTasks(ctx, k); err != nil {
		return err
	}
	if err := setTriagePending(ctx, a.svc.pool, k, id, last, newest, len(fresh), false); err != nil {
		return err
	}
	return a.openTask(ctx, in, k, id, len(fresh))
}

// carryOn is a poll that finds a batch already in flight: it opens no new
// task, it asks for the batch's own task again. Open wakes it if its run
// died. If the task is closed, nothing is working the batch any more and
// it is settled as it stands (a batch that was shown moves on, one that
// was not is dropped); if the agent has used all its runs on the task, the
// batch is dropped with nothing counted against its mail. Either way the
// poll goes on to read the mailbox again (again is true).
func (a *TaskApp) carryOn(ctx context.Context, in agenthooks.PollInput, k triageKey, batch uuid.UUID, count int) (again bool, err error) {
	var res agenthooks.Opened
	out := agenthooks.OutcomeInfra
	if a.heldByAnother(ctx, in, k, batch) {
		// The binding now names a different agent: the old one's task
		// can't be woken for it. The batch is dropped, uncounted, and
		// the mail read again by a new task.
		if err := a.cancelPendingTask(ctx, k, batch, "The binding moved to another agent; its mail is read again in a new task."); err != nil {
			return false, err
		}
		res.Exhausted = true
	} else if res, err = a.askForTask(ctx, in, k, batch, count); err != nil {
		return false, err
	}
	switch {
	case res.Closed:
		out = agenthooks.OutcomeCompleted
	case res.Exhausted:
	default:
		return false, nil
	}
	settled, serr := settleTriagePending(ctx, a.svc.pool, k, batch, out, triageBatchSize, false)
	a.afterSettle(ctx, k, in.Binding.AgentUserID, batch, settled, serr)
	return serr == nil, serr
}

// heldByAnother reports whether the batch's open task is assigned to
// a different agent than the binding's (the binding was repointed).
func (a *TaskApp) heldByAnother(ctx context.Context, in agenthooks.PollInput, k triageKey, batch uuid.UUID) bool {
	var assignee *uuid.UUID
	err := a.svc.pool.QueryRow(ctx, `
		SELECT assignee_user_id FROM app_tasks
		WHERE tenant_id = $1 AND dedup_key = $2 AND status NOT IN ('done', 'cancelled')`,
		k.TenantID, "trigger:"+k.BindingID.String()+":"+batchDedupKey(batch)).Scan(&assignee)
	if err != nil || assignee == nil || *assignee == in.Binding.AgentUserID {
		return false
	}
	// Only another agent means a repoint: the person who took the task for
	// herself has not moved the binding.
	var isAgent bool
	err = a.svc.pool.QueryRow(ctx, `SELECT is_agent FROM users WHERE tenant_id = $1 AND id = $2`, k.TenantID, *assignee).Scan(&isAgent)
	return err == nil && isAgent
}

// cancelPendingTask cancels the open task of one batch, found by its key.
func (a *TaskApp) cancelPendingTask(ctx context.Context, k triageKey, batch uuid.UUID, why string) error {
	var id uuid.UUID
	err := a.svc.pool.QueryRow(ctx, `
		SELECT id FROM app_tasks WHERE tenant_id = $1 AND dedup_key = $2 AND status NOT IN ('done', 'cancelled')`,
		k.TenantID, "trigger:"+k.BindingID.String()+":"+batchDedupKey(batch)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("finding a batch's task: %w", err)
	}
	return a.cancelBatchTask(ctx, k.TenantID, id, why)
}

// dropOptedOut clears the batches of people who are no longer polled (they
// opted out): the batch's task is cancelled and the cursor stays, so the
// mail is read if they opt in again.
func (a *TaskApp) dropOptedOut(ctx context.Context, in agenthooks.PollInput) {
	rows, err := a.svc.pool.Query(ctx, `
		SELECT user_id, pending_batch_id FROM app_task_triage_mailboxes
		WHERE tenant_id = $1 AND binding_id = $2 AND pending_batch_id IS NOT NULL AND NOT (user_id = ANY($3))`,
		in.Binding.TenantID, in.Binding.ID, in.People)
	if err != nil {
		slog.Warn("email.new_mail: looking for batches of people who opted out", "error", err)
		return
	}
	type held struct{ user, batch uuid.UUID }
	var all []held
	for rows.Next() {
		var h held
		if err := rows.Scan(&h.user, &h.batch); err == nil {
			all = append(all, h)
		}
	}
	rows.Close()
	for _, h := range all {
		k := triageKey{TenantID: in.Binding.TenantID, BindingID: in.Binding.ID, UserID: h.user}
		if err := a.cancelPendingTask(ctx, k, h.batch, "The person turned this off, so their mail was not read."); err != nil {
			slog.Warn("email.new_mail: cancelling an opted-out batch's task", "error", err)
		}
		if err := dropPendingBatch(ctx, a.svc.pool, k, h.batch); err != nil {
			slog.Warn("email.new_mail: clearing an opted-out batch", "error", err)
		}
	}
}

// mailDeleted drops what was kept for a binding that was deleted.
func (a *TaskApp) mailDeleted(ctx context.Context, b agenthooks.Binding) {
	if err := a.cancelBindingTasks(ctx, b); err != nil {
		slog.Warn("email.new_mail: cancelling a deleted binding's batch tasks", "error", err)
	}
	for _, table := range []string{"app_task_triage_mailboxes", "app_task_triage_mail"} {
		if _, err := a.svc.pool.Exec(ctx, "DELETE FROM "+table+" WHERE tenant_id = $1 AND binding_id = $2", b.TenantID, b.ID); err != nil {
			slog.Warn("email.new_mail: dropping a deleted binding's rows", "table", table, "error", err)
		}
	}
}

func (a *TaskApp) openTask(ctx context.Context, in agenthooks.PollInput, k triageKey, batch uuid.UUID, count int) error {
	res, err := a.askForTask(ctx, in, k, batch, count)
	if err == nil && res.Skipped != "" {
		slog.Info("email.new_mail: the agent cannot take the batch yet", "binding_id", k.BindingID, "why", res.Skipped)
	}
	return err
}

func (a *TaskApp) askForTask(ctx context.Context, in agenthooks.PollInput, k triageKey, batch uuid.UUID, count int) (agenthooks.Opened, error) {
	return in.Open(ctx, agenthooks.TaskSpec{
		Title:       "Triage new mail for " + a.personName(ctx, k.TenantID, k.UserID),
		Description: fmt.Sprintf("%d new message(s) in the inbox to triage. The mail itself is shown to the agent when its run starts.", count),
		DedupKey:    batchDedupKey(batch),
		Subject:     &k.UserID,
		WakeIfDead:  true,
	})
}

// supersedeTasks cancels what is left of this binding's earlier batches
// for the person: a batch that was halved, or that its run could not
// finish, leaves its task open and failed, and the next batch's task
// takes its place.
func (a *TaskApp) supersedeTasks(ctx context.Context, k triageKey) error {
	ids, err := a.openBatchTasks(ctx, k)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := a.cancelBatchTask(ctx, k.TenantID, id, "This batch was not finished; its mail is read again in a new task."); err != nil {
			return err
		}
	}
	return nil
}

// cancelBindingTasks cancels every open batch task of a binding.
func (a *TaskApp) cancelBindingTasks(ctx context.Context, b agenthooks.Binding) error {
	rows, err := a.svc.pool.Query(ctx, `
		SELECT id FROM app_tasks
		WHERE tenant_id = $1 AND dedup_key LIKE $2 AND status NOT IN ('done', 'cancelled')`,
		b.TenantID, "trigger:"+b.ID.String()+":mail:%")
	if err != nil {
		return fmt.Errorf("finding a binding's batch tasks: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return fmt.Errorf("reading a binding's batch tasks: %w", err)
	}
	for _, id := range ids {
		if err := a.cancelBatchTask(ctx, b.TenantID, id, "The binding was deleted."); err != nil {
			return err
		}
	}
	return nil
}
