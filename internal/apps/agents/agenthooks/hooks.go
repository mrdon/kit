// Package agenthooks is how other apps plug into named agents without
// importing the agents app, which imports them. It holds registries and
// nothing else: the trigger kinds (triggers.go), the handlers told when a
// person answers a card an agent drafted (and the fixed choices such a
// card carries, drafts.go), and the briefing gates.
//
// It imports no app, so any app may register here from its Init.
package agenthooks

import (
	"context"
	"errors"
	"sync"

	"github.com/google/uuid"
)

// Outcome is how a run on a trigger's task ended, as far as the trigger
// kind needs to tell the cases apart.
type Outcome int

const (
	// OutcomeCompleted: the agent finished the run properly.
	OutcomeCompleted Outcome = iota
	// OutcomeLimit: the run reached its turn limit before finishing.
	OutcomeLimit
	// OutcomeFailed: the model stopped without finishing, with nothing
	// wrong underneath it.
	OutcomeFailed
	// OutcomeInfra: the run never had a fair try: the model API or the
	// key failed, the budget ran out, or it was cut off. Says nothing
	// about the work it was given.
	OutcomeInfra
)

// Notice is something Kit tells people on a briefing card, outside any
// run. User nil sends it to the workspace's admins.
type Notice struct {
	TenantID uuid.UUID
	User     *uuid.UUID
	Title    string
	Body     string
}

var notifier func(ctx context.Context, n Notice) error

// SetNotifier is called by the agents app, which can file cards.
func SetNotifier(f func(ctx context.Context, n Notice) error) {
	mu.Lock()
	defer mu.Unlock()
	notifier = f
}

// Notify files a notice. It reports an error when nothing can file one.
func Notify(ctx context.Context, n Notice) error {
	mu.RLock()
	f := notifier
	mu.RUnlock()
	if f == nil {
		return errNoNotifier
	}
	return f(ctx, n)
}

var errNoNotifier = errors.New("nothing is registered to file notices")

// BriefingGate is asked before a run about one person files a briefing.
// runTask is the task the run is working, when it is on one. An error
// refuses the briefing; its text is shown to the model.
type BriefingGate func(ctx context.Context, tenantID, subject uuid.UUID, runTask *uuid.UUID) error

// RegisterBriefingGate adds (or replaces) a gate every briefing a subject
// run files passes through.
func RegisterBriefingGate(name string, g BriefingGate) {
	mu.Lock()
	defer mu.Unlock()
	gates[name] = g
}

// BriefingAllowed asks every gate whether a run about subject may file
// one more briefing.
func BriefingAllowed(ctx context.Context, tenantID, subject uuid.UUID, runTask *uuid.UUID) error {
	mu.RLock()
	gs := make([]BriefingGate, 0, len(gates))
	for _, g := range gates {
		gs = append(gs, g)
	}
	mu.RUnlock()
	for _, g := range gs {
		if err := g(ctx, tenantID, subject, runTask); err != nil {
			return err
		}
	}
	return nil
}

var (
	mu       sync.RWMutex
	answered []DraftAnswerHandler
	gates    = map[string]BriefingGate{}
)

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
