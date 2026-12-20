package agents

// Helpers for the trigger tests: a fake poll kind that records what it is
// asked, and a way to make bindings of it.

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

type settledCall struct {
	Binding agenthooks.Binding
	Task    agenthooks.TaskRef
	Outcome agenthooks.Outcome
}

// fakeKind is a poll kind whose polls and settles are recorded. onPoll,
// when set, is what a poll does (open tasks).
type fakeKind struct {
	name string

	mu      sync.Mutex
	polls   []agenthooks.PollInput
	settled []settledCall
	onPoll  func(ctx context.Context, in agenthooks.PollInput) error
}

func (f *fakeKind) pollCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.polls)
}

func (f *fakeKind) lastPoll() agenthooks.PollInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.polls[len(f.polls)-1]
}

func (f *fakeKind) outcomes() []agenthooks.Outcome {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []agenthooks.Outcome
	for _, s := range f.settled {
		out = append(out, s.Outcome)
	}
	return out
}

// registerFake registers a fake kind under a fresh name, with the traits
// tune sets, and removes it when the test ends.
func registerFake(t *testing.T, tune func(*agenthooks.TriggerKind)) *fakeKind {
	t.Helper()
	f := &fakeKind{name: "test." + uuid.NewString()[:8]}
	k := agenthooks.TriggerKind{
		Name: f.name, Description: "A fake kind for tests.",
		Poll: func(ctx context.Context, in agenthooks.PollInput) error {
			f.mu.Lock()
			f.polls = append(f.polls, in)
			hook := f.onPoll
			f.mu.Unlock()
			if hook != nil {
				return hook(ctx, in)
			}
			return nil
		},
		Settled: func(_ context.Context, b agenthooks.Binding, tk agenthooks.TaskRef, out agenthooks.Outcome) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.settled = append(f.settled, settledCall{b, tk, out})
		},
	}
	if tune != nil {
		tune(&k)
	}
	if err := agenthooks.RegisterTriggerKind(k); err != nil {
		t.Fatalf("registering fake kind: %v", err)
	}
	t.Cleanup(func() { agenthooks.UnregisterTriggerKind(f.name) })
	return f
}

// bind connects a kind to an agent in the marketing role, as the admin.
func (w *world) bind(kind, agent string) *TriggerBinding {
	w.t.Helper()
	b, err := w.svc.CreateBinding(w.ctx, w.admin, BindingInput{Kind: kind, Agent: ptr(agent), Role: ptr(roleMarketing)})
	if err != nil {
		w.t.Fatalf("binding %s to %s: %v", kind, agent, err)
	}
	return b
}

func (w *world) poll(kind string) error {
	w.t.Helper()
	return w.svc.PollKind(w.ctx, kind, w.tenant.ID)
}

func (w *world) bindingNow(id uuid.UUID) *TriggerBinding {
	w.t.Helper()
	b, err := getBinding(w.ctx, w.pool, w.tenant.ID, id)
	if err != nil || b == nil {
		w.t.Fatalf("loading binding: %v", err)
	}
	return b
}

// opensOne is a poll that opens one task with a fixed dedup key.
func opensOne(key string) func(context.Context, agenthooks.PollInput) error {
	return func(ctx context.Context, in agenthooks.PollInput) error {
		_, err := in.Open(ctx, agenthooks.TaskSpec{Title: "Do the thing", DedupKey: key + in.Binding.ID.String()})
		return err
	}
}

// primaryRole sets the one role that owns a person's tasks.
func (w *world) primaryRole(c *services.Caller, role string) {
	w.t.Helper()
	id, err := services.ResolveRoleID(w.ctx, w.pool, w.tenant.ID, role)
	if err != nil {
		w.t.Fatalf("role %s: %v", role, err)
	}
	if err := models.SetUserPrimaryRoleID(w.ctx, w.pool, w.tenant.ID, c.UserID, &id); err != nil {
		w.t.Fatalf("setting primary role: %v", err)
	}
}

// externalTool returns a grantable tool that leaves Kit.
func externalTool(t *testing.T) string {
	t.Helper()
	for _, g := range GrantableTools() {
		if g.Effect == services.EffectExternal {
			return g.Name
		}
	}
	t.Fatal("no grantable external tool")
	return ""
}
