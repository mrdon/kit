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
	_, total, err := CancelPendingForJobs(ctx, tenantID, []uuid.UUID{jobID}, "")
	return total, err
}

// CancelPendingForJobs cancels the pending decision cards filed by any of
// jobIDs. With tool set, only cards that have an option calling that tool
// are cancelled: that is what revoking a tool from an agent needs.
//
// It returns the jobs that lost a card they were waiting on (a gate card,
// which resumes its job when answered), and the total cancelled. A job
// whose only cancelled cards were ones it drafted and moved on from is not
// in the first list.
func CancelPendingForJobs(ctx context.Context, tenantID uuid.UUID, jobIDs []uuid.UUID, tool string) (waiting []uuid.UUID, total int, err error) {
	if instance == nil || instance.svc == nil || instance.svc.pool == nil {
		return nil, 0, errors.New("cards app not initialised")
	}
	if len(jobIDs) == 0 {
		return nil, 0, nil
	}
	rows, err := instance.svc.pool.Query(ctx, `
		UPDATE app_cards c
		SET state = 'cancelled', terminal_at = now(), updated_at = now()
		FROM app_card_decisions d
		WHERE d.tenant_id = c.tenant_id AND d.card_id = c.id
		  AND c.tenant_id = $1 AND d.origin_job_id = ANY($2) AND c.state = 'pending'
		  AND ($3 = '' OR EXISTS (
		        SELECT 1 FROM app_card_decision_options o
		        WHERE o.tenant_id = c.tenant_id AND o.card_id = c.id AND o.tool_name = $3))
		RETURNING d.origin_job_id, d.origin_session_id IS NOT NULL`,
		tenantID, jobIDs, tool)
	if err != nil {
		return nil, 0, fmt.Errorf("cancelling cards for jobs: %w", err)
	}
	defer rows.Close()
	seen := map[uuid.UUID]bool{}
	for rows.Next() {
		var jobID uuid.UUID
		var resumes bool
		if err := rows.Scan(&jobID, &resumes); err != nil {
			return nil, 0, fmt.Errorf("scanning cancelled card: %w", err)
		}
		total++
		if resumes && !seen[jobID] {
			seen[jobID] = true
			waiting = append(waiting, jobID)
		}
	}
	return waiting, total, rows.Err()
}

// PendingOriginJobs returns the jobs that still have a pending decision
// card pointing at them. The agents app keeps those jobs out of its prune:
// the card's link to its job is how an answer finds its way back to the
// task, and how the job's tool policy is checked at approval.
func PendingOriginJobs(ctx context.Context, tenantID uuid.UUID) ([]uuid.UUID, error) {
	if instance == nil || instance.svc == nil || instance.svc.pool == nil {
		return nil, errors.New("cards app not initialised")
	}
	rows, err := instance.svc.pool.Query(ctx, `
		SELECT DISTINCT d.origin_job_id
		FROM app_card_decisions d
		JOIN app_cards c ON c.tenant_id = d.tenant_id AND c.id = d.card_id
		WHERE d.tenant_id = $1 AND d.origin_job_id IS NOT NULL
		  AND c.state IN ('pending', 'resolving')`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("listing jobs with pending cards: %w", err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning job id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
