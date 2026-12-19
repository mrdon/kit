package cards

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// CancelPendingForJob cancels every pending decision card that a job
// filed, and reports how many there were. The agents app calls it when the
// work a card was asking about is over before anyone answered: the task
// was closed, or the card sat for a week. A cancelled card leaves the feed
// and can no longer be approved, so the call it was holding never runs.
//
// Only pending cards are touched. One that is mid-resolve (its tool is
// running right now) is left to finish.
func CancelPendingForJob(ctx context.Context, tenantID, jobID uuid.UUID) (int, error) {
	if instance == nil || instance.svc == nil || instance.svc.pool == nil {
		return 0, errors.New("cards app not initialised")
	}
	tag, err := instance.svc.pool.Exec(ctx, `
		UPDATE app_cards c
		SET state = 'cancelled', terminal_at = now(), updated_at = now()
		FROM app_card_decisions d
		WHERE d.tenant_id = c.tenant_id AND d.card_id = c.id
		  AND c.tenant_id = $1 AND d.origin_job_id = $2 AND c.state = 'pending'`,
		tenantID, jobID)
	if err != nil {
		return 0, fmt.Errorf("cancelling cards for job: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
