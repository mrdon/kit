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

// triageKey names one mailbox's place: a person's mailbox as read for one
// trigger binding. The older schedule path has no binding and uses the nil
// UUID, so its places never meet a binding's.
type triageKey struct {
	TenantID, BindingID, UserID uuid.UUID
}

// triageMailbox is one mailbox's place.
type triageMailbox struct {
	UIDValidity uint32
	LastUID     uint32
	// ReadThrough is the date of the newest mail the binding has dealt
	// with, which a renumbered mailbox is placed again from.
	ReadThrough *time.Time
	Failures    int
	// BatchSize is how many messages the next batch may hold: the
	// default, or less while a batch that could not be finished is
	// being narrowed down.
	BatchSize int
	// PendingBatch is the batch in flight, if there is one, and
	// PendingCount how many messages it holds.
	PendingBatch *uuid.UUID
	PendingCount int
	PendingShown bool
	// FetchFailures is how many reads in a row could not open the
	// mailbox, the last at FetchFailedAt.
	FetchFailures int
	FetchFailedAt *time.Time
	// CreatedAt is when the place was first set.
	CreatedAt time.Time
}

// getTriageMailbox loads a mailbox's place. ok is false until a first read
// has placed it; mb still carries the backoff of a mailbox that has never
// opened.
func getTriageMailbox(ctx context.Context, pool *pgxpool.Pool, k triageKey) (mb triageMailbox, ok bool, err error) {
	var validity, last int64
	var placed bool
	err = pool.QueryRow(ctx, `
		SELECT placed, uid_validity, last_uid, read_through, failures, COALESCE(batch_size, 0),
		       pending_batch_id, COALESCE(pending_count, 0), pending_shown, fetch_failures, fetch_failed_at, created_at
		FROM app_task_triage_mailboxes
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3`, k.TenantID, k.BindingID, k.UserID).
		Scan(&placed, &validity, &last, &mb.ReadThrough, &mb.Failures, &mb.BatchSize,
			&mb.PendingBatch, &mb.PendingCount, &mb.PendingShown, &mb.FetchFailures, &mb.FetchFailedAt, &mb.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return mb, false, nil
	}
	if err != nil {
		return mb, false, fmt.Errorf("loading triage mailbox: %w", err)
	}
	mb.UIDValidity, mb.LastUID = uint32(validity), uint32(last)
	return mb, placed, nil
}

// placeTriageMailbox sets where a mailbox is read from next, dropping
// any batch in flight: used on first read and when the server renumbers
// the folder.
func placeTriageMailbox(ctx context.Context, pool *pgxpool.Pool, k triageKey, mb triageMailbox) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO app_task_triage_mailboxes (tenant_id, binding_id, user_id, uid_validity, last_uid, read_through)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, binding_id, user_id) DO UPDATE SET
			placed = true, uid_validity = EXCLUDED.uid_validity, last_uid = EXCLUDED.last_uid,
			read_through = EXCLUDED.read_through,
			pending_uid = NULL, pending_date = NULL, pending_batch_id = NULL, pending_count = NULL, pending_shown = false,
			failures = 0, batch_size = NULL, fetch_failures = 0, fetch_failed_at = NULL, updated_at = now()`,
		k.TenantID, k.BindingID, k.UserID, int64(mb.UIDValidity), int64(mb.LastUID), mb.ReadThrough)
	if err != nil {
		return fmt.Errorf("placing triage mailbox: %w", err)
	}
	return nil
}

// noteFetchFailure records that the mailbox would not open.
func noteFetchFailure(ctx context.Context, pool *pgxpool.Pool, k triageKey) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO app_task_triage_mailboxes
			(tenant_id, binding_id, user_id, placed, uid_validity, last_uid, fetch_failures, fetch_failed_at)
		VALUES ($1, $2, $3, false, 0, 0, 1, now())
		ON CONFLICT (tenant_id, binding_id, user_id) DO UPDATE SET
			fetch_failures = app_task_triage_mailboxes.fetch_failures + 1, fetch_failed_at = now()`,
		k.TenantID, k.BindingID, k.UserID)
	if err != nil {
		return fmt.Errorf("recording a mailbox that would not open: %w", err)
	}
	return nil
}

// clearFetchFailure records that the mailbox opened.
func clearFetchFailure(ctx context.Context, pool *pgxpool.Pool, k triageKey) error {
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes SET fetch_failures = 0, fetch_failed_at = NULL
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND fetch_failures > 0`,
		k.TenantID, k.BindingID, k.UserID)
	if err != nil {
		return fmt.Errorf("clearing a mailbox's backoff: %w", err)
	}
	return nil
}

// advanceTriageMailbox moves a mailbox past a batch nothing needs to be
// done with (every message in it already handled elsewhere).
func advanceTriageMailbox(ctx context.Context, pool *pgxpool.Pool, k triageKey, lastUID uint32) error {
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes
		SET last_uid = GREATEST(last_uid, $4), pending_uid = NULL, pending_date = NULL, pending_batch_id = NULL,
		    pending_count = NULL, pending_shown = false, failures = 0, updated_at = now()
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3`, k.TenantID, k.BindingID, k.UserID, int64(lastUID))
	if err != nil {
		return fmt.Errorf("advancing triage mailbox: %w", err)
	}
	return nil
}

// advanceReadThrough records how far in time a binding has dealt with a
// person's mail. A Date header is whatever the sender wrote: one in the
// future must not move it past mail that has not arrived yet, and an old
// one must not pull it back.
func advanceReadThrough(ctx context.Context, pool *pgxpool.Pool, k triageKey, newest *time.Time) error {
	if newest == nil {
		return nil
	}
	mark := *newest
	if now := time.Now(); mark.After(now) {
		mark = now
	}
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mailboxes SET read_through = GREATEST(COALESCE(read_through, $4), $4), updated_at = now()
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3`, k.TenantID, k.BindingID, k.UserID, mark)
	if err != nil {
		return fmt.Errorf("recording how far the mail was dealt with: %w", err)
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
// copy of that UID the subject's mailbox was shown to this binding.
func linkTriageTask(ctx context.Context, pool *pgxpool.Pool, k triageKey, uid uint32, taskID uuid.UUID) error {
	_, err := pool.Exec(ctx, `
		UPDATE app_task_triage_mail SET task_id = $5
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND uid = $4 AND task_id IS NULL
		  AND uid_validity = (SELECT max(uid_validity) FROM app_task_triage_mail
		                      WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND uid = $4)`,
		k.TenantID, k.BindingID, k.UserID, int64(uid), taskID)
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
