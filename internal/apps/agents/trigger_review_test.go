package agents

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/task"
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

func TestPersonalTasks_AreTheSubjectsAlone(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	if _, err := w.svc.SetRoles(w.ctx, w.admin, a.Name, nil); err != nil {
		t.Fatalf("roles: %v", err) // the agent holds no role: the opt-in is what lets it work
	}
	mate := w.person("Role Mate", roleMarketing)
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.Personal = true; k.SetsSubject = true })
	b := w.bind(f.name, a.Name)
	if _, err := w.svc.SetOptin(w.ctx, w.maya, b.ID, true); err != nil {
		t.Fatalf("opt in: %v", err)
	}
	var opened agenthooks.Opened
	f.onPoll = func(ctx context.Context, in agenthooks.PollInput) error {
		p := w.maya.UserID
		var err error
		opened, err = in.Open(ctx, agenthooks.TaskSpec{Title: "Mail", DedupKey: "m", Subject: &p})
		return err
	}
	if err := w.poll(f.name); err != nil || opened.TaskID == uuid.Nil {
		t.Fatalf("poll: %v, %+v", err, opened)
	}
	tk, _ := w.taskNow(opened.TaskID)
	var scopeUser *uuid.UUID
	if err := w.pool.QueryRow(w.ctx, `SELECT user_id FROM scopes WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, tk.ScopeID).Scan(&scopeUser); err != nil || scopeUser == nil || *scopeUser != w.maya.UserID {
		t.Fatalf("task scope user = %v (%v), want Maya", scopeUser, err)
	}
	canSee := func(c *services.Caller) bool { _, _, err := taskGet(w, c, opened.TaskID); return err == nil }
	for who, want := range map[string]bool{"maya": true, "admin": true, "agent": true, "mate": false, "omar": false} {
		c := map[string]*services.Caller{"maya": w.maya, "admin": w.admin, "agent": w.callerFor(a.UserID), "mate": mate, "omar": w.omar}[who]
		if got := canSee(c); got != want {
			t.Errorf("%s sees the personal task = %v, want %v", who, got, want)
		}
	}
	// The roleless agent can still do the work and close the task.
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}))
	w.runDue()
	if r := w.onlyRun(); r.Status != StatusCompleted {
		t.Errorf("run = %s / %q, want completed", r.Status, r.Error)
	}
	wantOutcomes(t, f, agenthooks.OutcomeCompleted)

	// A person with no opt-in, or who is not opted in, is not opened for.
	other := w.omar.UserID
	f.onPoll = func(ctx context.Context, in agenthooks.PollInput) error {
		_, err := in.Open(ctx, agenthooks.TaskSpec{Title: "x", DedupKey: "n", Subject: &other})
		if err == nil {
			t.Error("opened a personal task about someone who did not opt in")
		}
		return nil
	}
	_ = w.poll(f.name)
}

func taskGet(w *world, c *services.Caller, id uuid.UUID) (*task.Task, []task.TaskEvent, error) {
	return task.Service().Get(w.ctx, c, id)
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
