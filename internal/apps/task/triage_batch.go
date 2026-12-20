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
// told.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/email"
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
)

// setTriagePending records the batch a run is about to be shown.
func setTriagePending(ctx context.Context, pool *pgxpool.Pool, tenantID, userID, runID uuid.UUID, lastUID uint32, newest time.Time, count int) error {
	var date *time.Time
	if !newest.IsZero() {
		date = &newest
	}
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes
		SET pending_uid = $3, pending_date = $4, pending_run_id = $5, pending_count = $6,
		    pending_tasks = 0, pending_briefings = 0, updated_at = now()
		WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID, int64(lastUID), date, runID, count)
	if err != nil {
		return fmt.Errorf("recording the batch in flight: %w", err)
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
}

// nextBatch decides, from how a run ended, where the mailbox goes. size
// is the limit the batch was fetched under, count how many messages the
// run was shown, failures how many runs in a row had already failed on
// it.
func nextBatch(out agenthooks.Outcome, size, count, failures, full int) (moved, passedOver bool, nextSize, nextFailures int) {
	switch {
	case out == agenthooks.OutcomeCompleted:
		return true, false, min(full, size*2), 0
	case out == agenthooks.OutcomeInfra:
		return false, false, size, failures
	case count > 1 && (out == agenthooks.OutcomeLimit || failures+1 >= triageHalveAfter):
		return false, false, max(1, count/2), 0
	case count > 1:
		return false, false, size, failures + 1
	case failures+1 >= triageMaxFailures:
		return true, true, 1, 0
	}
	return false, false, 1, failures + 1
}

// settleTriagePending ends a run's batch: see the note at the top.
func settleTriagePending(ctx context.Context, pool *pgxpool.Pool, tenantID, userID, runID uuid.UUID, out agenthooks.Outcome, full int) (settledBatch, error) {
	var res settledBatch
	tx, err := pool.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("settling the batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pendingUID int64
	var date *time.Time
	var count, failures, size int
	err = tx.QueryRow(ctx, `
		SELECT pending_uid, pending_date, COALESCE(pending_count, 0), failures, COALESCE(batch_size, $4)
		FROM app_task_triage_mailboxes
		WHERE tenant_id = $1 AND user_id = $2 AND pending_run_id = $3 FOR UPDATE`,
		tenantID, userID, runID, full).Scan(&pendingUID, &date, &count, &failures, &size)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, nil // not this run's batch any more
	}
	if err != nil {
		return res, fmt.Errorf("settling the batch: %w", err)
	}
	if count == 0 {
		count = size // a batch recorded before its size was kept
	}
	moved, passed, nextSize, nextFailures := nextBatch(out, size, count, failures, full)
	var sizeCol *int
	if nextSize < full {
		sizeCol = &nextSize
	}
	if _, err := tx.Exec(ctx, `
		UPDATE app_task_triage_mailboxes SET
			last_uid = CASE WHEN $3 THEN GREATEST(last_uid, pending_uid) ELSE last_uid END,
			failures = $4, batch_size = $5,
			pending_uid = NULL, pending_date = NULL, pending_run_id = NULL, pending_count = NULL, updated_at = now()
		WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID, moved, nextFailures, sizeCol); err != nil {
		return res, fmt.Errorf("settling the batch: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return res, fmt.Errorf("settling the batch: %w", err)
	}
	res.Moved = moved
	if moved {
		res.Newest = date
	}
	if passed {
		res.PassedOver = uint32(pendingUID)
	}
	return res, nil
}

// claimTriageMail records that a run is being shown a message and reports
// whether it is this mailbox's to handle. It is not when the same
// Message-ID was already shown from another copy in this mailbox. Another
// mailbox's copy is that mailbox's business: mail to two people is each
// one's to triage. Claiming again (a batch read again after a failed run)
// keeps the message and moves it to the run now reading it.
func claimTriageMail(ctx context.Context, pool *pgxpool.Pool, r triageRun, validity uint32, m email.Mail) (bool, error) {
	_, err := pool.Exec(ctx, `
		INSERT INTO app_task_triage_mail
			(tenant_id, user_id, uid_validity, uid, message_id, from_addr, subject, agent_user_id, run_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (tenant_id, user_id, uid_validity, uid) DO UPDATE SET run_id = EXCLUDED.run_id`,
		r.TenantID, r.Subject, int64(validity), int64(m.UID), m.MessageID, m.From, m.Subject, r.AgentUserID, r.RunID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return false, nil // this Message-ID is already here under another UID
	}
	if err != nil {
		return false, fmt.Errorf("claiming a message: %w", err)
	}
	return true, nil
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
// of time, the place of a message that has not arrived yet.
func mailInFlight(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID, uid uint32) (batchMail, error) {
	var m batchMail
	var validity int64
	err := pool.QueryRow(ctx, `
		SELECT tm.uid_validity, tm.from_addr, tm.subject
		FROM app_task_triage_mail tm
		JOIN app_task_triage_mailboxes mb ON mb.tenant_id = tm.tenant_id AND mb.user_id = tm.user_id
		WHERE tm.tenant_id = $1 AND tm.user_id = $2 AND tm.uid = $3
		  AND tm.run_id = mb.pending_run_id AND tm.uid_validity = mb.uid_validity`,
		tenantID, userID, int64(uid)).Scan(&validity, &m.From, &m.Subject)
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
func takeRunQuota(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID, column string) error {
	if column != "pending_tasks" && column != "pending_briefings" {
		return fmt.Errorf("unknown quota %q", column)
	}
	var inFlight, taken bool
	err := pool.QueryRow(ctx, `
		WITH cur AS (
			SELECT 1 FROM app_task_triage_mailboxes
			WHERE tenant_id = $1 AND user_id = $2 AND pending_run_id IS NOT NULL
		), upd AS (
			UPDATE app_task_triage_mailboxes SET `+column+` = `+column+` + 1
			WHERE tenant_id = $1 AND user_id = $2 AND pending_run_id IS NOT NULL
			  AND `+column+` < COALESCE(pending_count, 0) + $3
			RETURNING 1
		)
		SELECT EXISTS (SELECT 1 FROM cur), EXISTS (SELECT 1 FROM upd)`,
		tenantID, userID, triageRunSlack).Scan(&inFlight, &taken)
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
func returnRunQuota(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID) {
	_, _ = pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes SET pending_tasks = GREATEST(pending_tasks - 1, 0)
		WHERE tenant_id = $1 AND user_id = $2 AND pending_run_id IS NOT NULL`, tenantID, userID)
}

// renumbered reports whether triage has seen this mailbox under more
// than one UIDVALIDITY, after which a bare UID no longer names one
// message.
func renumbered(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID) (bool, error) {
	var n int
	err := pool.QueryRow(ctx, `
		SELECT count(DISTINCT uid_validity) FROM app_task_triage_mail
		WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID).Scan(&n)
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
