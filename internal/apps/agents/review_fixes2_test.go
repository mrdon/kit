package agents

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/models"
)

// A run still marked running whose task is gone cannot be resumed (its
// prompt is built from the task): it ends as interrupted, and the process
// does not panic.
func TestPreflight_ARunningRunWithNoTaskEndsInsteadOfResuming(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	w.assign("Write a post", a.UserID)
	run := w.onlyRun()
	for _, q := range []string{
		`UPDATE jobs SET status = 'running', claimed_at = now() - interval '2 hours' WHERE tenant_id = $1 AND id = $2`,
	} {
		if _, err := w.pool.Exec(w.ctx, q, w.tenant.ID, *run.JobID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE agent_runs SET status = 'running', started_at = now(), task_id = NULL WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := models.RecoverStuckTasks(w.ctx, w.pool, time.Hour); err != nil {
		t.Fatal(err)
	}
	w.runDue()
	after, _ := getRun(w.ctx, w.pool, w.tenant.ID, run.ID)
	if after.Status != StatusFailed || !strings.Contains(after.Error, "interrupted") {
		t.Errorf("run = %s / %q, want failed as interrupted", after.Status, after.Error)
	}
	if n := len(w.llm.calls()); n != 0 {
		t.Errorf("the run called the model %d time(s)", n)
	}
}

// A Deleted hook runs on a context that outlives the request that deleted
// the agent or binding, and a panic in it is contained.
func TestDeletedHooks_RunDetachedAndContained(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	var live []bool
	f := registerFake(t, func(k *agenthooks.TriggerKind) {
		k.Deleted = func(ctx context.Context, _ agenthooks.Binding) {
			live = append(live, ctx.Err() == nil)
		}
	})
	b := w.bind(f.name, a.Name)
	cancelled, cancel := context.WithCancel(w.ctx)
	cancel()
	runDeletedHooks(cancelled, []TriggerBinding{*b})
	if len(live) != 1 || !live[0] {
		t.Errorf("hook saw a cancelled context: %v", live)
	}

	p := registerFake(t, func(k *agenthooks.TriggerKind) {
		k.Deleted = func(context.Context, agenthooks.Binding) { panic("boom") }
	})
	pb := w.bind(p.name, a.Name)
	if err := w.svc.DeleteBinding(w.ctx, w.admin, pb.ID); err != nil {
		t.Fatalf("a panicking Deleted hook broke DeleteBinding: %v", err)
	}
	if bs, _ := w.svc.ListBindings(w.ctx, w.admin, "", a.Name); len(bs) != 1 {
		t.Errorf("bindings after the delete = %d, want the other one", len(bs))
	}
}

// Settings must be a JSON object; null or empty means no settings.
func TestBinding_SettingsMustBeAnObject(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	f := registerFake(t, nil)
	for _, bad := range []string{`[1]`, `"x"`, `5`, `true`} {
		_, err := w.svc.CreateBinding(w.ctx, w.admin, BindingInput{Kind: f.name, Agent: ptr(a.Name), Role: ptr(roleMarketing), Settings: json.RawMessage(bad)})
		if err == nil || !strings.Contains(err.Error(), "JSON object") {
			t.Errorf("settings %s: err = %v, want a JSON object error", bad, err)
		}
	}
	for _, ok := range []string{``, `null`, `{}`} {
		b, err := w.svc.CreateBinding(w.ctx, w.admin, BindingInput{Kind: f.name, Agent: ptr(a.Name), Role: ptr(roleMarketing), Settings: json.RawMessage(ok)})
		if err != nil {
			t.Fatalf("settings %q: %v", ok, err)
		}
		if string(b.Settings) != "{}" {
			t.Errorf("settings %q stored as %s, want {}", ok, b.Settings)
		}
	}
}
