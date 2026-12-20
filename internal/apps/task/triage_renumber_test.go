package task

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// A mailbox seen under two numberings by two different bindings counts as
// renumbered for both: task dedup keys are shared across bindings.
func TestRenumbered_CountsAcrossBindings(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	agent := f.admin.ID
	for i, validity := range []int{1, 2} {
		if _, err := f.pool.Exec(ctx, `
			INSERT INTO app_task_triage_mail (tenant_id, binding_id, user_id, uid_validity, uid, agent_user_id, batch_id)
			VALUES ($1, $2, $3, $4, 1, $5, $6)`,
			f.tenant.ID, uuid.New(), f.alice.ID, validity, agent, uuid.New()); err != nil {
			t.Fatalf("row %d: %v", i, err)
		}
	}
	k := triageKey{TenantID: f.tenant.ID, BindingID: uuid.New(), UserID: f.alice.ID}
	if got, err := renumbered(ctx, f.pool, k); err != nil || !got {
		t.Errorf("renumbered = %v (%v), want true: two bindings saw two numberings", got, err)
	}
}
