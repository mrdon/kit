package task

// Claiming a message for a mailbox's triage, once.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/email"
)

// claimTriageMail records that a run is being shown a message and reports
// whether it is this mailbox's to handle. It is not when the same
// Message-ID was already shown from another copy in this mailbox, from
// the same sender and with the same Date. A Message-ID is the sender's to
// choose, so a mail that merely reuses one (a spoofed copy sent ahead of
// the real message) does not hide the real one: it is kept under a key
// derived from the ID, sender and date. Another mailbox's copy is that
// mailbox's business: mail to two people is each one's to triage, and a
// second binding on one mailbox sees it as a first.
// Claiming again (a batch read again after a failed run) keeps the
// message and moves it to the run now reading it.
func claimTriageMail(ctx context.Context, pool *pgxpool.Pool, k triageKey, agent, batch uuid.UUID, validity uint32, m email.Mail) (bool, error) {
	key, dup, err := triageMailKey(ctx, pool, k, validity, m)
	if err != nil || dup {
		return false, err
	}
	var date *time.Time
	if !m.Date.IsZero() {
		date = &m.Date
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO app_task_triage_mail
			(tenant_id, binding_id, user_id, uid_validity, uid, message_id, from_addr, subject, agent_user_id, batch_id, mail_date)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (tenant_id, binding_id, user_id, uid_validity, uid) DO UPDATE SET batch_id = EXCLUDED.batch_id`,
		k.TenantID, k.BindingID, k.UserID, int64(validity), int64(m.UID), key, m.From, m.Subject, agent, batch, date)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return false, nil // this Message-ID, sender and date are already here under another UID
	}
	if err != nil {
		return false, fmt.Errorf("claiming a message: %w", err)
	}
	return true, nil
}

// triageMailKey is the message_id a message is recorded under: its own,
// unless another message already holds that ID in this mailbox with a
// different sender or date, in which case it is the ID with a short hash
// of sender and date. dup is true when the earlier message is the same
// one (same sender, same date).
func triageMailKey(ctx context.Context, pool *pgxpool.Pool, k triageKey, validity uint32, m email.Mail) (key string, dup bool, err error) {
	if m.MessageID == "" {
		return "", false, nil
	}
	var from string
	var date *time.Time
	err = pool.QueryRow(ctx, `
		SELECT from_addr, mail_date FROM app_task_triage_mail
		WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3 AND message_id = $4
		  AND NOT (uid_validity = $5 AND uid = $6)`,
		k.TenantID, k.BindingID, k.UserID, m.MessageID, int64(validity), int64(m.UID)).Scan(&from, &date)
	if errors.Is(err, pgx.ErrNoRows) {
		return m.MessageID, false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("looking for an earlier copy: %w", err)
	}
	if sameSender(from, m.From) && (date == nil || date.Truncate(time.Second).Equal(m.Date.Truncate(time.Second))) {
		return "", true, nil
	}
	sum := sha256.Sum256([]byte(normalAddr(m.From) + "\n" + m.Date.UTC().Truncate(time.Second).Format(time.RFC3339)))
	return m.MessageID + "#" + hex.EncodeToString(sum[:6]), false, nil
}

func sameSender(a, b string) bool { return normalAddr(a) == normalAddr(b) }

// normalAddr is the bare, lower-cased address of a From value.
func normalAddr(from string) string {
	if a, err := mail.ParseAddress(from); err == nil {
		return strings.ToLower(a.Address)
	}
	return strings.ToLower(strings.TrimSpace(from))
}
