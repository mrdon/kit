package agents

import (
	"context"
	"fmt"
	"time"
)

// overBudgetAtStart ends a queued run that would start with the agent's
// daily budget already spent. The budget is checked when a run is queued,
// but a poll can queue one run per person and the runs ahead of this one
// may have used what was left: without a second look here the budget
// could be overrun by a whole poll's worth. A run being resumed after an
// approval is let through, since its work is already under way.
func (a *AgentsApp) overBudgetAtStart(ctx context.Context, rc *runCtx) (stop bool, err error) {
	if rc.run.Status != StatusQueued {
		return false, nil
	}
	since := localMidnight(rc.tenant.Timezone, time.Now())
	spent, err := spendSince(ctx, a.pool, rc.tenant.ID, rc.agent.UserID, since)
	if err != nil {
		return false, err
	}
	if spent < rc.agent.DailyBudgetUSD {
		return false, nil
	}
	summary := fmt.Sprintf(
		"%s has spent $%.2f today, which reaches its daily budget of $%.2f, so this run did not start. It can run again tomorrow, or an admin can raise the budget (update_agent daily_budget_usd).",
		rc.agent.Name, spent, rc.agent.DailyBudgetUSD)
	// Admins are told once a day per trigger binding, not once per task.
	bindingID := runBindingID(ctx, a.pool, rc.run)
	first := bindingID != nil && !anySkippedBudgetSince(ctx, a.pool, rc.tenant.ID, *bindingID, since)
	if _, err := endRun(ctx, a.pool, rc.tenant.ID, rc.run.ID, StatusSkippedBudget, summary, ""); err != nil {
		return true, err
	}
	if first {
		tellAdmins(ctx, rc.tenant.ID, "An agent has spent its daily budget", summary)
	}
	return true, nil
}
