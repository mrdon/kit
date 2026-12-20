// Package agenthooks is how other apps plug into named agents without
// importing the agents app, which imports them. It holds registries and
// nothing else: the groups of people a schedule can fan out over, the
// handlers told when a person answers a card an agent drafted (and the
// fixed choices such a card carries, drafts.go), and the kinds of agent
// Kit can set up in one step (builtins.go).
//
// It imports no app, so any app may register here from its Init.
package agenthooks

import (
	"context"
	"sort"
	"sync"

	"github.com/google/uuid"
)

// Run identifies one scheduled run about one person.
type Run struct {
	TenantID    uuid.UUID
	AgentUserID uuid.UUID
	RunID       uuid.UUID
	Subject     uuid.UUID
}

// Prepared is what a subject set hands a run before the model is called.
type Prepared struct {
	// Skip, when set, ends the run there as completed with this as its
	// summary: there was nothing for the model to do.
	Skip string
	// Brief is put in front of the model after the schedule's own
	// instructions. It is data the code gathered, not instructions.
	Brief string
}

// SubjectSet is a named group of people an agent's schedule runs for, one
// run each. The run's subject is set from it by the fan-out, never by a
// model or a caller.
type SubjectSet struct {
	// Name is what a schedule refers to it by.
	Name string
	// Description is shown to the admin choosing one.
	Description string
	// Subjects lists the people as of now.
	Subjects func(ctx context.Context, tenantID uuid.UUID) ([]uuid.UUID, error)
	// Prepare, when set, runs at the start of each run, in code, before
	// any model call.
	Prepare func(ctx context.Context, r Run) (Prepared, error)
	// Finished, when set, is told how a run that Prepare let through
	// ended. completed is true only when the agent finished it properly.
	Finished func(ctx context.Context, r Run, completed bool)
}

var (
	mu       sync.RWMutex
	sets     = map[string]SubjectSet{}
	answered []DraftAnswerHandler
)

// RegisterSubjectSet adds (or replaces) a subject set.
func RegisterSubjectSet(s SubjectSet) {
	mu.Lock()
	defer mu.Unlock()
	sets[s.Name] = s
}

// SubjectSetByName finds a registered subject set.
func SubjectSetByName(name string) (SubjectSet, bool) {
	mu.RLock()
	defer mu.RUnlock()
	s, ok := sets[name]
	return s, ok
}

// SubjectSets lists the registered sets by name.
func SubjectSets() []SubjectSet {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]SubjectSet, 0, len(sets))
	for _, s := range sets {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// DraftAnswer is a person's answer to a decision card an agent drafted
// while working a task.
type DraftAnswer struct {
	TenantID uuid.UUID
	TaskID   uuid.UUID
	// OptionID and OptionLabel are the option the person picked.
	OptionID    string
	OptionLabel string
	// AnsweredBy is the person who answered.
	AnsweredBy uuid.UUID
}

// DraftAnswerHandler is told about every such answer and ignores the ones
// that are not about its own tasks. It runs after the card is resolved,
// so it has no error to return.
type DraftAnswerHandler func(ctx context.Context, a DraftAnswer)

// OnDraftAnswered registers a handler. An app that opens tasks for an
// agent uses it to act, in code, on the answer to the card that came back.
func OnDraftAnswered(h DraftAnswerHandler) {
	mu.Lock()
	defer mu.Unlock()
	answered = append(answered, h)
}

// DraftAnswered tells every handler. Called by the agents app.
func DraftAnswered(ctx context.Context, a DraftAnswer) {
	mu.RLock()
	hs := append([]DraftAnswerHandler(nil), answered...)
	mu.RUnlock()
	for _, h := range hs {
		h(ctx, a)
	}
}
