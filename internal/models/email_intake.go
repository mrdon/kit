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
}

// GetEmailIntakeLegacy reads the old row; the zero value if they never
// used the old intake.
func GetEmailIntakeLegacy(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID) (EmailIntakeLegacy, error) {
	var out EmailIntakeLegacy
	err := pool.QueryRow(ctx, `
		SELECT last_scanned_at, extra_instructions FROM app_task_email_intake WHERE tenant_id = $1 AND user_id = $2`,
		tenantID, userID).Scan(&out.Watermark, &out.Notes)
	if errors.Is(err, pgx.ErrNoRows) {
		return EmailIntakeLegacy{}, nil
	}
	if err != nil {
		return EmailIntakeLegacy{}, fmt.Errorf("reading the old email intake row: %w", err)
	}
	return out, nil
}
