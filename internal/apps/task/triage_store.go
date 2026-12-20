package task

// Rows behind inbox triage: where each mailbox has been read to, and
// which messages have been shown to a run.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/email"
)

// triageMailbox is one mailbox's place.
type triageMailbox struct {
	UIDValidity uint32
	LastUID     uint32
	LegacyMark  *time.Time
	Failures    int
}

func getTriageMailbox(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID) (mb triageMailbox, ok bool, err error) {
	var validity, last int64
	err = pool.QueryRow(ctx, `
		SELECT uid_validity, last_uid, legacy_mark, failures FROM app_task_triage_mailboxes
		WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID).
		Scan(&validity, &last, &mb.LegacyMark, &mb.Failures)
	if errors.Is(err, pgx.ErrNoRows) {
		return mb, false, nil
	}
	if err != nil {
		return mb, false, fmt.Errorf("loading triage mailbox: %w", err)
	}
	mb.UIDValidity, mb.LastUID = uint32(validity), uint32(last)
	return mb, true, nil
}

// placeTriageMailbox sets where a mailbox is read from next, dropping
// any batch in flight: used on first enable, when the legacy scan has
// moved on since, and when the server renumbers the folder.
func placeTriageMailbox(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID, mb triageMailbox) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO app_task_triage_mailboxes (tenant_id, user_id, uid_validity, last_uid, legacy_mark)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (tenant_id, user_id) DO UPDATE SET
			uid_validity = EXCLUDED.uid_validity, last_uid = EXCLUDED.last_uid, legacy_mark = EXCLUDED.legacy_mark,
			pending_uid = NULL, pending_date = NULL, pending_run_id = NULL, failures = 0, updated_at = now()`,
		tenantID, userID, int64(mb.UIDValidity), int64(mb.LastUID), mb.LegacyMark)
	if err != nil {
		return fmt.Errorf("placing triage mailbox: %w", err)
	}
	return nil
}

// advanceTriageMailbox moves a mailbox past a batch nothing needs to be
// done with (every message in it already handled elsewhere).
func advanceTriageMailbox(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID, lastUID uint32) error {
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes
		SET last_uid = GREATEST(last_uid, $3), pending_uid = NULL, pending_date = NULL, pending_run_id = NULL,
		    failures = 0, updated_at = now()
		WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID, int64(lastUID))
	if err != nil {
		return fmt.Errorf("advancing triage mailbox: %w", err)
	}
	return nil
}

// setTriagePending records the batch a run is about to be shown.
func setTriagePending(ctx context.Context, pool *pgxpool.Pool, tenantID, userID, runID uuid.UUID, lastUID uint32, newest time.Time) error {
	var date *time.Time
	if !newest.IsZero() {
		date = &newest
	}
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes
		SET pending_uid = $3, pending_date = $4, pending_run_id = $5, updated_at = now()
		WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID, int64(lastUID), date, runID)
	if err != nil {
		return fmt.Errorf("recording the batch in flight: %w", err)
	}
	return nil
}

// settleTriagePending ends a run's batch. A finished run moves the
// mailbox past it. A run that did not finish leaves it to be read again,
// up to maxFailures times: after that the batch is passed over, because a
// batch that can never be finished would otherwise hold the mailbox, and
// spend the agent's budget, for ever. newest is the batch's newest mail
// date when the mailbox moved (for the legacy watermark), gaveUp whether
// it moved by giving up.
func settleTriagePending(ctx context.Context, pool *pgxpool.Pool, tenantID, userID, runID uuid.UUID, completed bool, maxFailures int) (moved bool, newest *time.Time, gaveUp bool, err error) {
	err = pool.QueryRow(ctx, `
		WITH cur AS (
			SELECT pending_uid, pending_date, failures FROM app_task_triage_mailboxes
			WHERE tenant_id = $1 AND user_id = $2 AND pending_run_id = $3 FOR UPDATE
		), upd AS (
			UPDATE app_task_triage_mailboxes m SET
				last_uid = CASE WHEN $4 OR cur.failures + 1 >= $5 THEN GREATEST(m.last_uid, cur.pending_uid) ELSE m.last_uid END,
				failures = CASE WHEN $4 OR cur.failures + 1 >= $5 THEN 0 ELSE cur.failures + 1 END,
				pending_uid = NULL, pending_date = NULL, pending_run_id = NULL, updated_at = now()
			FROM cur WHERE m.tenant_id = $1 AND m.user_id = $2
		)
		SELECT ($4 OR cur.failures + 1 >= $5), cur.pending_date, (NOT $4 AND cur.failures + 1 >= $5) FROM cur`,
		tenantID, userID, runID, completed, maxFailures).Scan(&moved, &newest, &gaveUp)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, false, nil // not this run's batch any more
	}
	if err != nil {
		return false, nil, false, fmt.Errorf("settling the batch: %w", err)
	}
	return moved, newest, gaveUp, nil
}

// setTriageLegacyMark records the legacy watermark as triage last wrote it.
func setTriageLegacyMark(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID, mark *time.Time) error {
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes SET legacy_mark = $3, updated_at = now()
		WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID, mark)
	if err != nil {
		return fmt.Errorf("recording the legacy watermark: %w", err)
	}
	return nil
}

// claimTriageMail records that a run is being shown a message and reports
// whether it is this mailbox's to handle. It is not when the same
// Message-ID was already shown from another mailbox in the workspace, or
// from another copy in this one. Claiming is idempotent for the same
// message, so a batch read again after a failed run keeps its mail.
func claimTriageMail(ctx context.Context, pool *pgxpool.Pool, r triageRun, validity uint32, m email.Mail) (bool, error) {
	if _, err := pool.Exec(ctx, `
		INSERT INTO app_task_triage_mail
			(tenant_id, user_id, uid_validity, uid, message_id, from_addr, subject, agent_user_id, run_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT DO NOTHING`,
		r.TenantID, r.Subject, int64(validity), int64(m.UID), m.MessageID, m.From, m.Subject, r.AgentUserID, r.RunID); err != nil {
		return false, fmt.Errorf("claiming a message: %w", err)
	}
	var mine bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM app_task_triage_mail
			WHERE tenant_id = $1 AND user_id = $2 AND uid_validity = $3 AND uid = $4)`,
		r.TenantID, r.Subject, int64(validity), int64(m.UID)).Scan(&mine)
	if err != nil {
		return false, fmt.Errorf("checking a message's claim: %w", err)
	}
	return mine, nil
}

// triageSource is the mail a task came from.
type triageSource struct {
	UserID      uuid.UUID // whose mailbox
	AgentUserID uuid.UUID
	From        string
	Subject     string
}

// linkTriageTask ties a task to the message it was made from: the newest
// copy of that UID the subject's mailbox was shown.
func linkTriageTask(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID, uid uint32, taskID uuid.UUID) error {
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mail SET task_id = $4
		WHERE tenant_id = $1 AND user_id = $2 AND uid = $3 AND task_id IS NULL
		  AND uid_validity = (SELECT max(uid_validity) FROM app_task_triage_mail
		                      WHERE tenant_id = $1 AND user_id = $2 AND uid = $3)`,
		tenantID, userID, int64(uid), taskID)
	if err != nil {
		return fmt.Errorf("linking a task to its email: %w", err)
	}
	return nil
}

func getTriageSource(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID uuid.UUID) (src triageSource, ok bool, err error) {
	err = pool.QueryRow(ctx, `
		SELECT user_id, agent_user_id, from_addr, subject FROM app_task_triage_mail
		WHERE tenant_id = $1 AND task_id = $2 ORDER BY created_at LIMIT 1`, tenantID, taskID).
		Scan(&src.UserID, &src.AgentUserID, &src.From, &src.Subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return src, false, nil
	}
	if err != nil {
		return src, false, fmt.Errorf("loading a task's email: %w", err)
	}
	return src, true, nil
}
