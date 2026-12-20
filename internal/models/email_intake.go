package models

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// EmailIntakeLegacy is what the retired email intake left for a person:
// how far it had read their mailbox (last_scanned_at) and the standing
// note they gave it (extra_instructions). The table stays in place and
// nothing writes it any more; the email.new_mail trigger reads it once,
// when a person is first placed.
type EmailIntakeLegacy struct {
	Watermark *time.Time
	Notes     string
	// Found is true when the person has a row; Enabled when they had the
	// old intake switched on.
	Found, Enabled bool
}

// GetEmailIntakeLegacy reads the old row; the zero value if they never
// used the old intake.
func GetEmailIntakeLegacy(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID) (EmailIntakeLegacy, error) {
	var out EmailIntakeLegacy
	err := pool.QueryRow(ctx, `
		SELECT last_scanned_at, extra_instructions, enabled FROM app_task_email_intake WHERE tenant_id = $1 AND user_id = $2`,
		tenantID, userID).Scan(&out.Watermark, &out.Notes, &out.Enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return EmailIntakeLegacy{}, nil
	}
	if err != nil {
		return EmailIntakeLegacy{}, fmt.Errorf("reading the old email intake row: %w", err)
	}
	out.Found = true
	return out, nil
}

// DisableEmailIntakeLegacy switches a person's old row off, so that it is
// never used to start a cursor again. It is the one write left to the
// table, which otherwise stays unused.
func DisableEmailIntakeLegacy(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID) error {
	if _, err := pool.Exec(ctx, `
		UPDATE app_task_email_intake SET enabled = false WHERE tenant_id = $1 AND user_id = $2 AND enabled`,
		tenantID, userID); err != nil {
		return fmt.Errorf("switching off the old email intake row: %w", err)
	}
	return nil
}
