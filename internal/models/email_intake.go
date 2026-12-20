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

// EmailIntakeWatermark is how far the retired email intake had read a
// person's mailbox (app_task_email_intake.last_scanned_at), or nil if they
// never used it. The table stays in place and nothing writes it any more;
// the email.new_mail trigger reads this once, to start where the old intake
// stopped.
func EmailIntakeWatermark(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID) (*time.Time, error) {
	var mark *time.Time
	err := pool.QueryRow(ctx, `
		SELECT last_scanned_at FROM app_task_email_intake WHERE tenant_id = $1 AND user_id = $2`,
		tenantID, userID).Scan(&mark)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // never used the old intake
	}
	if err != nil {
		return nil, fmt.Errorf("reading the old email intake watermark: %w", err)
	}
	return mark, nil
}
