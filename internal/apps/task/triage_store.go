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
)

// triageMailbox is one mailbox's place.
type triageMailbox struct {
	UIDValidity uint32
	LastUID     uint32
	LegacyMark  *time.Time
	Failures    int
	// BatchSize is how many messages the next batch may hold: the
	// default, or less while a batch that could not be finished is
	// being narrowed down.
	BatchSize int
}

func getTriageMailbox(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID) (mb triageMailbox, ok bool, err error) {
	var validity, last int64
	err = pool.QueryRow(ctx, `
		SELECT uid_validity, last_uid, legacy_mark, failures, COALESCE(batch_size, 0) FROM app_task_triage_mailboxes
		WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID).
		Scan(&validity, &last, &mb.LegacyMark, &mb.Failures, &mb.BatchSize)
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
			pending_uid = NULL, pending_date = NULL, pending_run_id = NULL, pending_count = NULL,
			failures = 0, batch_size = NULL, updated_at = now()`,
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
		    pending_count = NULL, failures = 0, updated_at = now()
		WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID, int64(lastUID))
	if err != nil {
		return fmt.Errorf("advancing triage mailbox: %w", err)
	}
	return nil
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
