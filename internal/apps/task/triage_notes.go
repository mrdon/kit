package task

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// intakeNotesName names the standing instruction the old intake's note
// becomes, so a second copy overwrites nothing and finds the first.
const intakeNotesName = "email-intake-notes"

// copyIntakeNotes turns the note a person gave the retired email intake
// into a standing instruction for the binding's agent about that person,
// the same kind they could write themselves, once: it does nothing for an
// empty note or when the person already has that instruction (by text) or a memory of any kind already has the name. The write is attributed to the person; the log carries no text.
func (a *TaskApp) copyIntakeNotes(ctx context.Context, k triageKey, notes string) error {
	notes = strings.TrimSpace(notes)
	if notes == "" {
		return nil
	}
	var agentID uuid.UUID
	if err := a.svc.pool.QueryRow(ctx, `
		SELECT agent_user_id FROM trigger_bindings WHERE tenant_id = $1 AND id = $2`,
		k.TenantID, k.BindingID).Scan(&agentID); err != nil {
		return fmt.Errorf("finding the binding's agent: %w", err)
	}
	var have bool
	if err := a.svc.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM memories
		 WHERE tenant_id = $1 AND agent_user_id = $2 AND subject_user_id = $3
		   AND ((kind = $4 AND content = $6) OR name = $5))`,
		k.TenantID, agentID, k.UserID, models.MemoryKindFeedback, intakeNotesName, notes).Scan(&have); err != nil {
		return fmt.Errorf("checking for an existing instruction: %w", err)
	}
	if have {
		return nil
	}
	_, _, err := models.SaveMemory(ctx, a.svc.pool, models.MemoryWrite{
		TenantID: k.TenantID, Writer: models.MemoryViewer{TenantID: k.TenantID, UserID: k.UserID},
		ScopeUserID: &agentID, AgentUserID: &agentID, SubjectUserID: &k.UserID,
		Content: notes, Kind: models.MemoryKindFeedback, Name: intakeNotesName,
		Description: "Your note to the old email intake",
		Cap:         services.MemoryScopeCap,
	})
	if err != nil {
		return fmt.Errorf("copying the old intake note: %w", err)
	}
	slog.Info("copied the old email intake note into a standing instruction",
		"tenant_id", k.TenantID, "user_id", k.UserID, "agent_user_id", agentID, "binding_id", k.BindingID)
	return nil
}
