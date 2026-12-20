package schedkind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/models"
)

// Register adds the kind. Called from the agents app's Init.
func Register() error {
	return agenthooks.RegisterTriggerKind(agenthooks.TriggerKind{
		Name: KindName,
		Description: "Opens a task for the agent on a cron, one per period (sales tax each month, a weekly review). " +
			"The task's title and description take period placeholders. It does not wait for the last period's task to close.",
		Settings: json.RawMessage(SettingsSchema),
		Validate: Validate,
		Fire:     fire,
		Saved:    saved,
		Removed:  removed,
	})
}

// fire opens the task for the period the instant names. The same period
// opens nothing the second time.
func fire(ctx context.Context, in agenthooks.PollInput) error {
	s, err := Parse(in.Binding.Settings)
	if err != nil {
		return fmt.Errorf("the binding's settings are no longer valid: %w", err)
	}
	if in.At.IsZero() {
		return errors.New("a schedule fires for an instant")
	}
	_, err = in.Open(ctx, s.Spec(in.At))
	return err
}

// saved keeps the binding's jobs row in step with it, in the same
// transaction: made with the binding, rescheduled when its cron changes,
// paused when it is switched off.
func saved(ctx context.Context, tx pgx.Tx, b agenthooks.Binding, enabled bool) error {
	s, err := Parse(b.Settings)
	if err != nil {
		return err
	}
	var tz string
	if err := tx.QueryRow(ctx, `SELECT timezone FROM tenants WHERE id = $1`, b.TenantID).Scan(&tz); err != nil {
		return fmt.Errorf("loading the workspace's timezone: %w", err)
	}
	return models.UpsertTriggerScheduleJobTx(ctx, tx, b.TenantID, b.AgentUserID, b.ID, "Schedule: "+s.Title, s.Cron, tz, enabled)
}

func removed(ctx context.Context, tx pgx.Tx, b agenthooks.Binding) error {
	return models.DeleteTriggerScheduleJobTx(ctx, tx, b.TenantID, b.ID)
}
