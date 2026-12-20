package agenthooks

// Trigger kinds: how an app or integration says "there is work" without
// importing the agents app. A kind is registered from the app's Init; a
// person connects it to an agent with a binding (data, in the agents app).
// The agents app runs each poll kind on the scheduler and opens tasks
// through the Open function it hands to Poll.

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// DefaultPollCron is how often a poll kind runs unless it says otherwise.
const DefaultPollCron = "*/15 * * * *"

// TriggerKind is a registered kind of trigger.
type TriggerKind struct {
	// Name is the stable identity, "<app>.<what>" ("email.new_mail").
	Name        string
	Description string
	// Settings is a JSON schema for a binding's settings, shown to
	// whoever creates one. Validate, when set, enforces what a schema
	// can't.
	Settings json.RawMessage
	Validate func(settings json.RawMessage) error

	// UntrustedInput: what the kind opens tasks from is text anyone can
	// write (mail). Such a kind refuses to bind to an agent that holds any
	// tool that leaves Kit.
	UntrustedInput bool
	// SetsSubject: the kind may put a person on the tasks it opens as
	// their subject. No other kind can.
	SetsSubject bool
	// Personal: the kind reads a person's own data, so it fires for a
	// person only if they opted in to the binding.
	Personal bool

	// SingleBinding: a workspace may have only one binding of the kind
	// (what it does for the workspace would otherwise be done twice).
	SingleBinding bool

	// PollCron overrides DefaultPollCron.
	PollCron string
	// Poll looks for work for one binding and opens tasks with in.Open.
	// Kinds with no Poll (a schedule) fire some other way.
	Poll func(ctx context.Context, in PollInput) error
	// Fire, for a kind that is not polled: what one firing of a binding
	// does, when whatever drives the kind (a jobs row) says it is time.
	// PollInput.At is the instant the firing stands for.
	Fire func(ctx context.Context, in PollInput) error
	// Saved, when set, runs inside the transaction that creates or changes
	// a binding, with the binding as it will be and whether it is on, so
	// a kind that keeps a row of its own (a schedule's job) can never be
	// out of step with it. An error rolls the change back.
	Saved func(ctx context.Context, tx pgx.Tx, b Binding, enabled bool) error
	// Removed is Saved's counterpart: it runs inside the transaction that
	// deletes a binding.
	Removed func(ctx context.Context, tx pgx.Tx, b Binding) error
	// Payload, when set, builds the data a run on one of the kind's tasks
	// starts from. The task itself holds only ids.
	Payload func(ctx context.Context, b Binding, t TaskRef) (string, error)
	// Settled, when set, is told how every run on one of the kind's tasks
	// ended, however it ended. A run refused while Poll is still running
	// (Open queued it and it was turned away) is settled after Poll
	// returns, never from inside Open, so Poll may hold a lock across Open.
	Settled func(ctx context.Context, b Binding, t TaskRef, out Outcome)
	// Deleted, when set, is told after a binding of the kind is deleted,
	// so the kind can drop what it kept for it.
	Deleted func(ctx context.Context, b Binding)
}

// Binding is one connection of a kind to an agent.
type Binding struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	Kind        string
	AgentUserID uuid.UUID
	RoleID      uuid.UUID
	Settings    json.RawMessage
}

// TaskRef names a task a binding opened.
type TaskRef struct {
	ID      uuid.UUID
	Title   string
	Subject *uuid.UUID
}

// PollInput is what one poll of one binding gets.
type PollInput struct {
	Binding Binding
	// At is the instant a Fire stands for (the scheduled time, which is
	// earlier than now when a firing is made up after downtime), in the
	// workspace's timezone. Zero for a poll.
	At time.Time
	// People are the people who opted in to the binding. Always nil for a
	// kind that is not Personal.
	People []uuid.UUID
	// Open opens one task for the binding's agent in its role.
	Open func(ctx context.Context, spec TaskSpec) (Opened, error)
}

// TaskSpec is a task a poll opens. DedupKey is required: it matches
// across every status, so a finished task is not opened again.
type TaskSpec struct {
	Title       string
	Description string
	Priority    string
	DueDate     *time.Time
	DedupKey    string
	// Subject is the person the task is about. Refused unless the kind
	// SetsSubject, and, for a Personal kind, unless they opted in.
	Subject *uuid.UUID
	// WakeIfDead: when the key matches a task that is still open and has
	// no run working it, queue a run on it again. For a kind that keeps
	// one task per piece of pending work and asks for it on every poll
	// until the work is settled.
	WakeIfDead bool
}

// Opened says what Open did. Skipped is why nothing was opened (the agent
// cannot take it); it is not an error.
//
// Existed means the dedup key matched a task already there. If that task is
// open and has no run working it, Open has queued a run on it again
// (Woke), so a kind that keeps one task per piece of pending work only has
// to call Open again to see it carried on. If it is closed (Closed), the
// work it stood for is over and nothing was queued. If the agent has
// already used all the runs it may spend on it (Exhausted), it can't be
// worked again and nothing was queued: the kind drops it and starts over.
type Opened struct {
	TaskID    uuid.UUID
	Existed   bool
	Skipped   string
	Woke      bool
	Closed    bool
	Exhausted bool
}

// SkipRun is returned by a Payload that finds the run has nothing to do
// (the person opted out since, the batch is gone). The run ends completed,
// with Why as its summary, without a session or a model call.
type SkipRun struct{ Why string }

func (e *SkipRun) Error() string { return "run skipped: " + e.Why }

var (
	// ErrKindRegistered is returned when a name is taken.
	ErrKindRegistered = errors.New("trigger kind already registered")
	kinds             = map[string]TriggerKind{}
	kindListeners     []func(TriggerKind)
)

// RegisterTriggerKind adds a kind. A name registers once; a second
// registration of it is an error, so two apps can't collide silently.
func RegisterTriggerKind(k TriggerKind) error {
	if k.Name == "" {
		return errors.New("a trigger kind needs a name")
	}
	mu.Lock()
	if _, ok := kinds[k.Name]; ok {
		mu.Unlock()
		return ErrKindRegistered
	}
	kinds[k.Name] = k
	ls := append([]func(TriggerKind){}, kindListeners...)
	mu.Unlock()
	for _, l := range ls {
		l(k)
	}
	return nil
}

// UnregisterTriggerKind removes a kind. Tests only.
func UnregisterTriggerKind(name string) {
	mu.Lock()
	defer mu.Unlock()
	delete(kinds, name)
}

// TriggerKindByName finds a registered kind.
func TriggerKindByName(name string) (TriggerKind, bool) {
	mu.RLock()
	defer mu.RUnlock()
	k, ok := kinds[name]
	return k, ok
}

// TriggerKinds lists the registered kinds by name.
func TriggerKinds() []TriggerKind {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]TriggerKind, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// OnTriggerKind calls f for every kind registered now and later. The
// agents app uses it to put each poll kind on the scheduler, whichever
// app's Init ran first.
func OnTriggerKind(f func(TriggerKind)) {
	mu.Lock()
	kindListeners = append(kindListeners, f)
	existing := make([]TriggerKind, 0, len(kinds))
	for _, k := range kinds {
		existing = append(existing, k)
	}
	mu.Unlock()
	for _, k := range existing {
		f(k)
	}
}
