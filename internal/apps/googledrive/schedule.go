package googledrive

import (
	"context"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
)

// registerSchedule declares the stage cleanup: bytes staged for a card that
// was skipped, cancelled or expired are cleared, not kept.
func (a *App) registerSchedule() {
	scheduler.RegisterScheduledTask(scheduler.ScheduledTask{
		Key:         "google_drive.sweep_stages",
		Description: "Clear Drive uploads staged for approval cards that were closed",
		DefaultCron: "*/10 * * * *",
		AppliesTo: func(ctx context.Context, tenantID uuid.UUID) bool {
			if a.pool == nil {
				return false
			}
			var has bool
			_ = a.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM app_drive_replace_stages WHERE tenant_id = $1)`, tenantID).Scan(&has)
			return has
		},
		Run: func(ctx context.Context, job models.Job) error {
			if a.pool == nil {
				return nil
			}
			return sweepStages(ctx, a.pool, job.TenantID)
		},
	})
}
