package agents

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/services"
)

func (w *world) optedIn(b uuid.UUID) []uuid.UUID {
	w.t.Helper()
	ids, err := optedIn(w.ctx, w.pool, w.tenant.ID, b)
	if err != nil {
		w.t.Fatalf("opt-ins: %v", err)
	}
	return ids
}

func TestOptins_ClearedWhenAPersonalBindingIsRepointed(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	other := w.agent("Other")
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.Personal = true })
	b := w.bind(f.name, a.Name)
	if _, err := w.svc.SetOptin(w.ctx, w.maya, b.ID, true); err != nil {
		t.Fatalf("opt in: %v", err)
	}
	// Changing settings or switching it off leaves the opt-in alone.
	if _, err := w.svc.UpdateBinding(w.ctx, w.admin, b.ID, BindingInput{Settings: []byte(`{"a":1}`), Enabled: ptr(false)}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if len(w.optedIn(b.ID)) != 1 {
		t.Fatal("a settings change dropped the opt-in")
	}
	if _, err := w.svc.UpdateBinding(w.ctx, w.admin, b.ID, BindingInput{Agent: ptr(other.Name)}); err != nil {
		t.Fatalf("repoint: %v", err)
	}
	if n := len(w.optedIn(b.ID)); n != 0 {
		t.Errorf("opt-ins after repointing = %d, want 0", n)
	}
}

func TestPersonalTasks_LandInTheSubjectsOwnRole(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	if _, err := w.svc.SetRoles(w.ctx, w.admin, a.Name, []string{roleMarketing, "kitchen"}); err != nil {
		t.Fatalf("roles: %v", err)
	}
	w.primaryRole(w.maya, roleMarketing)
	both := w.person("Two Roles", roleMarketing, "kitchen")
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.Personal = true; k.SetsSubject = true })
	b, err := w.svc.CreateBinding(w.ctx, w.admin, BindingInput{Kind: f.name, Agent: ptr(a.Name), Role: ptr("kitchen")})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	for _, c := range []*services.Caller{w.maya, both} {
		if _, err := w.svc.SetOptin(w.ctx, c, b.ID, true); err != nil {
			t.Fatalf("opt in: %v", err)
		}
	}
	var opened agenthooks.Opened
	f.onPoll = func(ctx context.Context, in agenthooks.PollInput) error {
		for i, p := range []uuid.UUID{w.maya.UserID, both.UserID} {
			o, err := in.Open(ctx, agenthooks.TaskSpec{Title: "Mail", DedupKey: "m" + string(rune('a'+i)), Subject: &p})
			if err != nil {
				return err
			}
			if i == 0 {
				opened = o
			}
		}
		return nil
	}
	if err := w.poll(f.name); err != nil {
		t.Fatalf("poll: %v", err)
	}
	var role string
	if err := w.pool.QueryRow(w.ctx, `
		SELECT r.name FROM app_tasks t JOIN scopes s ON s.id = t.scope_id JOIN roles r ON r.id = s.role_id
		WHERE t.tenant_id = $1 AND t.id = $2`, w.tenant.ID, opened.TaskID).Scan(&role); err != nil || role != roleMarketing {
		t.Errorf("task role = %q (%v), want the subject's own role, marketing, not the binding's kitchen", role, err)
	}
	if n := len(w.runs()); n != 1 {
		t.Errorf("runs = %d, want 1: the two-role person has no single role and is skipped", n)
	}
	if got := w.bindingNow(b.ID); !strings.Contains(got.LastError, "no single role") {
		t.Errorf("binding should say why a person was skipped: %q", got.LastError)
	}
}

func TestDedupKeys_AreNamespacedPerBinding(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	f := registerFake(t, nil)
	f.onPoll = func(ctx context.Context, in agenthooks.PollInput) error {
		_, err := in.Open(ctx, agenthooks.TaskSpec{Title: "Same", DedupKey: "same"})
		return err
	}
	w.bind(f.name, a.Name)
	w.bind(f.name, a.Name)
	if err := w.poll(f.name); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if n := len(w.runs()); n != 2 {
		t.Errorf("runs = %d, want one task per binding", n)
	}
}

func TestUntrustedGuard_SurvivesDeletingTheBinding(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Reader")
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.UntrustedInput = true })
	f.onPoll = opensOne("gone:")
	b := w.bind(f.name, a.Name)
	if err := w.poll(f.name); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if err := w.svc.DeleteBinding(w.ctx, w.admin, b.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := grantTool(w.ctx, w.pool, w.tenant.ID, a.UserID, externalTool(t), w.admin.UserID); err != nil {
		t.Fatalf("grant: %v", err)
	}
	w.runDue()
	if run := w.onlyRun(); run.Status != StatusFailed || !strings.Contains(run.Error, "leaves Kit") {
		t.Errorf("run = %s / %q, want the guard to hold with the binding gone", run.Status, run.Error)
	}
}

func TestSettled_RefusedRunIsSettledAfterPollReturns(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{DailyBudgetUSD: ptr(0.0)}); err != nil {
		t.Fatalf("budget: %v", err)
	}
	f := registerFake(t, nil)
	var insidePoll = -1
	f.onPoll = func(ctx context.Context, in agenthooks.PollInput) error {
		if _, err := opensOne("defer:")(ctx, in), error(nil); err != nil {
			return err
		}
		insidePoll = len(f.outcomes())
		return nil
	}
	w.bind(f.name, a.Name)
	if err := w.poll(f.name); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if insidePoll != 0 {
		t.Errorf("Settled ran %d time(s) inside Poll, want 0", insidePoll)
	}
	wantOutcomes(t, f, agenthooks.OutcomeInfra)
}

func TestBindings_LastErrorHiddenFromThoseWhoCannotEdit(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.Personal = true })
	b := w.bind(f.name, a.Name)
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	_ = w.poll(f.name)
	if w.bindingNow(b.ID).LastError == "" {
		t.Fatal("setup: binding should be refused with a reason")
	}
	seen := func(c *services.Caller) BindingView {
		vs, err := w.svc.ListBindings(w.ctx, c, "", "")
		if err != nil || len(vs) != 1 {
			t.Fatalf("list: %d, %v", len(vs), err)
		}
		return vs[0]
	}
	if v := seen(w.omar); v.CanEdit || v.LastError != "" || v.Settings != nil {
		t.Errorf("a non-editor sees %+v", v)
	}
	if v := seen(w.maya); v.LastError == "" {
		t.Error("an editor should see the reason")
	}
	if _, err := w.svc.CreateBinding(w.ctx, nil, BindingInput{Kind: f.name}); err == nil {
		t.Error("a nil caller should be refused, not panic")
	}
}
