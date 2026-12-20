package task

// The batch a triage run is working: what it was shown, how it ended,
// and how large the next one may be.
//
// A batch a run cannot finish is never simply passed over. If the run
// did not get a fair try (the model API or the key failed, the budget
// ran out, Kit was restarted under it) nothing is counted and the same
// batch is read again. If it ran out of turns, or twice stopped without
// finishing, the next batch is half the size. Only one message, alone in
// its batch, that fails three times is passed over, and then people are
// told. A run that ends in an infrastructure outcome more than
// triageMaxInfra times in a row on one batch is counted as a failure.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
)

const (
	// triageMaxFailures is how many times one message, alone in its
	// batch, may fail before the mailbox moves past it.
	triageMaxFailures = 3
	// triageHalveAfter is how many runs in a row may stop without
	// finishing a batch before it is halved.
	triageHalveAfter = 2
	// triageRunSlack is how many tasks or briefings a run may make beyond
	// one per message in its batch.
	triageRunSlack = 3
	// triageMaxInfra is how many runs in a row on one batch may end for
	// a reason that says nothing about its mail before the next counts
	// as a failure: a message that breaks the run in a way that looks
	// like an outage must not stall the mailbox for ever.
	triageMaxInfra = 12
)

// setTriagePending records the batch a run is about to be shown. shown is
// true when the batch is already in the run's hands (the older schedule
// path builds it as the run starts); a trigger's batch is shown later, by
// its payload.
func setTriagePending(ctx context.Context, pool *pgxpool.Pool, k triageKey, batch uuid.UUID, lastUID uint32, newest time.Time, count int, shown bool) error {
	var date *time.Time
	if !newest.IsZero() {
		date = &newest
	}
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes
		SET pending_uid = $4, pending_date = $5, pending_batch_id = $6, pending_count = $7, pending_shown = $8,
		    pending_tasks = 0, pending_briefings = 0, updated_at = now()
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3`,
		k.TenantID, k.BindingID, k.UserID, int64(lastUID), date, batch, count, shown)
	if err != nil {
		return fmt.Errorf("recording the batch in flight: %w", err)
	}
	return nil
}

// markTriageShown records that the batch in flight has been put in front
// of a run. A run that ends before this has not looked at any of its mail.
func markTriageShown(ctx context.Context, pool *pgxpool.Pool, k triageKey, batch uuid.UUID) error {
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes SET pending_shown = true, updated_at = now()
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND pending_batch_id = $4`,
		k.TenantID, k.BindingID, k.UserID, batch)
	if err != nil {
		return fmt.Errorf("marking the batch shown: %w", err)
	}
	return nil
}

// settledBatch is what settling a batch did to its mailbox.
type settledBatch struct {
	// Moved: the mailbox is past the batch.
	Moved bool
	// Newest is the batch's newest mail date, when the mailbox moved.
	Newest *time.Time
	// PassedOver is the UID of the one message given up on, or 0.
	PassedOver uint32
	// Kept: the same batch stays in flight, to be worked again (the run
	// never had a fair try).
	Kept bool
	// Found: the batch was this mailbox's batch in flight.
	Found bool
}

// nextBatch decides, from how a run ended, where the mailbox goes. size
// is the limit the batch was fetched under, count how many messages the
// run was shown, failures how many runs in a row had already failed on
// it.
func nextBatch(out agenthooks.Outcome, size, count, failures, full int) (moved, passedOver bool, nextSize, nextFailures int) {
	switch out { //nolint:exhaustive // every other outcome is a failure of the batch
	case agenthooks.OutcomeCompleted:
		return true, false, min(full, size*2), 0
	case agenthooks.OutcomeInfra:
		return false, false, size, failures
	}
	return nextBatchFailing(out, size, count, failures)
}

// nextBatchFailing is nextBatch for a run that did not finish the batch
// through no fault of the infrastructure.
func nextBatchFailing(out agenthooks.Outcome, size, count, failures int) (moved, passedOver bool, nextSize, nextFailures int) {
	switch {
	case count > 1 && (out == agenthooks.OutcomeLimit || failures+1 >= triageHalveAfter):
		return false, false, max(1, count/2), 0
	case count > 1:
		return false, false, size, failures + 1
	case failures+1 >= triageMaxFailures:
		return true, true, 1, 0
	}
	return false, false, 1, failures + 1
}

// batchState is a mailbox's batch in flight, as settling reads it.
type batchState struct {
	pendingUID                   int64
	date                         *time.Time
	count, failures, size, infra int
	shown                        bool
}

// settleTriagePending ends a batch: see the note at the top. keepOnInfra
// leaves the batch in flight when its run never had a fair try, so the
// same task is worked again; without it the batch is dropped and read
// again from the cursor.
func settleTriagePending(ctx context.Context, pool *pgxpool.Pool, k triageKey, batch uuid.UUID, out agenthooks.Outcome, full int, keepOnInfra bool) (settledBatch, error) {
	var res settledBatch
	tx, err := pool.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("settling the batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var st batchState
	err = tx.QueryRow(ctx, `
		SELECT pending_uid, pending_date, COALESCE(pending_count, 0), failures, COALESCE(batch_size, $5), infra_runs, pending_shown
		FROM app_task_triage_mailboxes
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND pending_batch_id = $4 FOR UPDATE`,
		k.TenantID, k.BindingID, k.UserID, batch, full).
		Scan(&st.pendingUID, &st.date, &st.count, &st.failures, &st.size, &st.infra, &st.shown)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, nil // not this batch any more
	}
	if err != nil {
		return res, fmt.Errorf("settling the batch: %w", err)
	}
	res.Found = true
	if st.count == 0 {
		st.count = st.size // a batch recorded before its size was kept
	}
	if !st.shown {
		// Nothing of this batch was put in front of the run (it was
		// refused, or skipped because the person opted out): there is
		// nothing to hold against its mail.
		if out == agenthooks.OutcomeCompleted {
			return res, clearBatch(ctx, tx, k)
		}
		out = agenthooks.OutcomeInfra
	}
	if out == agenthooks.OutcomeInfra && st.infra >= triageMaxInfra {
		out, st.infra = agenthooks.OutcomeFailed, 0 // too many in a row to be an outage
	}
	if out == agenthooks.OutcomeInfra && keepOnInfra {
		res.Kept = true
		if _, err := tx.Exec(ctx, `
			UPDATE app_task_triage_mailboxes SET infra_runs = $5, pending_shown = false, updated_at = now()
			WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND pending_batch_id = $4`,
			k.TenantID, k.BindingID, k.UserID, batch, st.infra+1); err != nil {
			return res, fmt.Errorf("settling the batch: %w", err)
		}
		return res, tx.Commit(ctx)
	}
	return res, settleAndClear(ctx, tx, k, st, out, full, &res)
}

// clearBatch drops the batch in flight without moving the cursor.
func clearBatch(ctx context.Context, tx pgx.Tx, k triageKey) error {
	if _, err := tx.Exec(ctx, `
		UPDATE app_task_triage_mailboxes SET
			pending_uid = NULL, pending_date = NULL, pending_batch_id = NULL, pending_count = NULL,
			pending_shown = false, updated_at = now()
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3`, k.TenantID, k.BindingID, k.UserID); err != nil {
		return fmt.Errorf("settling the batch: %w", err)
	}
	return tx.Commit(ctx)
}

// settleAndClear applies a run's outcome to the mailbox and drops the
// batch in flight.
func settleAndClear(ctx context.Context, tx pgx.Tx, k triageKey, st batchState, out agenthooks.Outcome, full int, res *settledBatch) error {
	moved, passed, nextSize, nextFailures := nextBatch(out, st.size, st.count, st.failures, full)
	nextInfra := 0
	if out == agenthooks.OutcomeInfra {
		nextInfra = st.infra + 1
	}
	var sizeCol *int
	if nextSize < full {
		sizeCol = &nextSize
	}
	if _, err := tx.Exec(ctx, `
		UPDATE app_task_triage_mailboxes SET
			last_uid = CASE WHEN $4 THEN GREATEST(last_uid, pending_uid) ELSE last_uid END,
			failures = $5, batch_size = $6, infra_runs = $7,
			pending_uid = NULL, pending_date = NULL, pending_batch_id = NULL, pending_count = NULL,
			pending_shown = false, updated_at = now()
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3`,
		k.TenantID, k.BindingID, k.UserID, moved, nextFailures, sizeCol, nextInfra); err != nil {
		return fmt.Errorf("settling the batch: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("settling the batch: %w", err)
	}
	res.Moved = moved
	if moved {
		res.Newest = st.date
	}
	if passed {
		res.PassedOver = uint32(st.pendingUID)
	}
	return nil
}

// batchMail is a message of the batch a run about userID is working.
type batchMail struct {
	UIDValidity uint32
	From        string
	Subject     string
}

// errNotInBatch: the UID is not one the run in flight was shown.
var errNotInBatch = errors.New("that uid is not in this run's batch")

// mailInFlight finds a message among those the run now reading the
// mailbox was shown. A UID from anywhere else (a number a message told
// the model to use) is refused: accepting it would let mail claim, ahead
// of time, the place of a message that has not arrived yet. batch, when
// the run's own batch is known, must also be the one in flight: a task
// left over from an earlier batch has no say in the current one.
func mailInFlight(ctx context.Context, pool *pgxpool.Pool, k triageKey, batch *uuid.UUID, uid uint32) (batchMail, error) {
	var m batchMail
	var validity int64
	err := pool.QueryRow(ctx, `
		SELECT tm.uid_validity, tm.from_addr, tm.subject
		FROM app_task_triage_mail tm
		JOIN app_task_triage_mailboxes mb
		  ON mb.tenant_id = tm.tenant_id AND mb.binding_id = tm.binding_id AND mb.user_id = tm.user_id
		WHERE tm.tenant_id = $1 AND tm.binding_id = $2 AND tm.user_id = $3 AND tm.uid = $4
		  AND tm.batch_id = mb.pending_batch_id AND tm.uid_validity = mb.uid_validity
		  AND ($5::uuid IS NULL OR tm.batch_id = $5)`,
		k.TenantID, k.BindingID, k.UserID, int64(uid), batch).Scan(&validity, &m.From, &m.Subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, errNotInBatch
	}
	if err != nil {
		return m, fmt.Errorf("looking up a message of the batch: %w", err)
	}
	m.UIDValidity = uint32(validity)
	return m, nil
}

// errRunQuota: the run has made as many tasks (or briefings) as its batch
// allows.
var errRunQuota = errors.New("this run has made as many as its batch allows")

// takeRunQuota counts one more task or briefing against the batch in
// flight. A run with no batch in flight (a subject set other than mail)
// is not counted here.
func takeRunQuota(ctx context.Context, pool *pgxpool.Pool, k triageKey, batch *uuid.UUID, column string) error {
	if column != "pending_tasks" && column != "pending_briefings" {
		return fmt.Errorf("unknown quota %q", column)
	}
	var inFlight, taken bool
	err := pool.QueryRow(ctx, `
		WITH cur AS (
			SELECT 1 FROM app_task_triage_mailboxes
			WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND pending_batch_id IS NOT NULL
			  AND ($5::uuid IS NULL OR pending_batch_id = $5)
		), upd AS (
			UPDATE app_task_triage_mailboxes SET `+column+` = `+column+` + 1
			WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND pending_batch_id IS NOT NULL
			  AND ($5::uuid IS NULL OR pending_batch_id = $5)
			  AND `+column+` < COALESCE(pending_count, 0) + $4
			RETURNING 1
		)
		SELECT EXISTS (SELECT 1 FROM cur), EXISTS (SELECT 1 FROM upd)`,
		k.TenantID, k.BindingID, k.UserID, triageRunSlack, batch).Scan(&inFlight, &taken)
	if err != nil {
		return fmt.Errorf("counting against the batch: %w", err)
	}
	if inFlight && !taken {
		return errRunQuota
	}
	return nil
}

// returnRunQuota gives back a count taken for something that was not
// made after all.
func returnRunQuota(ctx context.Context, pool *pgxpool.Pool, k triageKey, batch *uuid.UUID) {
	_, _ = pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes SET pending_tasks = GREATEST(pending_tasks - 1, 0)
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND pending_batch_id IS NOT NULL
		  AND ($4::uuid IS NULL OR pending_batch_id = $4)`, k.TenantID, k.BindingID, k.UserID, batch)
}

// renumbered reports whether triage has seen this mailbox under more
// than one UIDVALIDITY, after which a bare UID no longer names one
// message.
func renumbered(ctx context.Context, pool *pgxpool.Pool, k triageKey) (bool, error) {
	var n int
	err := pool.QueryRow(ctx, `
		SELECT count(DISTINCT uid_validity) FROM app_task_triage_mail
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3`, k.TenantID, k.BindingID, k.UserID).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("checking the mailbox's numbering: %w", err)
	}
	return n > 1, nil
}

// failingMailboxes returns the people whose last three triage runs all
// failed before reading any mail (the mailbox would not open), with when
// the last of them ended.
func failingMailboxes(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (map[uuid.UUID]time.Time, error) {
	rows, err := pool.Query(ctx, `
		SELECT on_behalf_of, max(finished_at) FROM (
			SELECT r.on_behalf_of, r.status, r.error, r.finished_at,
			       row_number() OVER (PARTITION BY r.on_behalf_of ORDER BY r.created_at DESC, r.id DESC) AS n
			FROM agent_runs r
			JOIN jobs j ON j.id = r.schedule_job_id AND j.tenant_id = r.tenant_id
			WHERE r.tenant_id = $1 AND r.on_behalf_of IS NOT NULL AND j.config->>'subjects' = $2
			  AND r.finished_at IS NOT NULL AND r.status <> 'skipped_budget'
		) x WHERE n <= 3
		GROUP BY on_behalf_of
		HAVING count(*) = 3 AND bool_and(status = 'failed' AND error LIKE $3)`,
		tenantID, SubjectSetEmailIntake, prepareFailedPrefix+"%")
	if err != nil {
		return nil, fmt.Errorf("listing failing mailboxes: %w", err)
	}
	defer rows.Close()
	out := map[uuid.UUID]time.Time{}
	for rows.Next() {
		var id uuid.UUID
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = at
	}
	return out, rows.Err()
}

// prepareFailedPrefix is how the agents app words a run that failed
// while its subject set was gathering what to work on.
const prepareFailedPrefix = "could not gather what to work on"
