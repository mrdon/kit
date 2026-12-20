package task

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// The Tasks settings page lists the workspace's email.new_mail bindings
// with the person's own switch, changes only that person's switch, and
// refuses a binding of another kind or another workspace.
func TestEmailIntakeTriggers_ListAndSetOneMansOptIn(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := &TaskApp{svc: f.svc}

	bind := func(kind string) uuid.UUID {
		id := uuid.New()
		if _, err := f.pool.Exec(ctx, `
			INSERT INTO trigger_bindings (tenant_id, id, kind, agent_user_id, role_id)
			VALUES ($1, $2, $3, $4, $5)`, f.tenant.ID, id, kind, f.admin.ID, f.memberRoleID); err != nil {
			t.Fatalf("binding: %v", err)
		}
		return id
	}
	mail, other := bind(TriggerEmailNewMail), bind("something.else")

	got, err := a.intakeTriggers(ctx, f.tenant.ID, f.alice.ID)
	if err != nil || len(got) != 1 || got[0].BindingID != mail || got[0].OptedIn {
		t.Fatalf("triggers = %+v, %v; want the one mail binding, not opted in", got, err)
	}
	if err := a.setIntakeTriggers(ctx, f.tenant.ID, f.alice.ID, map[string]bool{mail.String(): true}); err != nil {
		t.Fatal(err)
	}
	if got, _ := a.intakeTriggers(ctx, f.tenant.ID, f.alice.ID); !got[0].OptedIn {
		t.Error("alice's opt-in was not recorded")
	}
	if got, _ := a.intakeTriggers(ctx, f.tenant.ID, f.bob.ID); got[0].OptedIn {
		t.Error("alice's opt-in turned on bob's")
	}
	if err := a.setIntakeTriggers(ctx, f.tenant.ID, f.alice.ID, map[string]bool{other.String(): true}); !errors.Is(err, errNoSuchTrigger) {
		t.Errorf("opting in to another kind of binding: %v", err)
	}
	if err := a.setIntakeTriggers(ctx, uuid.New(), f.alice.ID, map[string]bool{mail.String(): true}); !errors.Is(err, errNoSuchTrigger) {
		t.Errorf("opting in to another workspace's binding: %v", err)
	}
	if err := a.setIntakeTriggers(ctx, f.tenant.ID, f.alice.ID, map[string]bool{mail.String(): false}); err != nil {
		t.Fatal(err)
	}
	if got, _ := a.intakeTriggers(ctx, f.tenant.ID, f.alice.ID); got[0].OptedIn {
		t.Error("alice could not turn it off again")
	}
}
