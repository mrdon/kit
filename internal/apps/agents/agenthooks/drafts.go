package agenthooks

import (
	"context"
	"sync"

	"github.com/google/uuid"
)

// Option is one choice on a decision card whose choices are fixed by code.
type Option struct {
	ID    string
	Label string
}

// DraftOptionsProvider returns the fixed choices for decision cards an
// agent drafts while working taskID, or nil when the task is not one of
// the provider's. An app that opens tasks for an agent (task.OpenForAgent)
// and acts on the answer in code registers one, so what "approve" means is
// decided by that code and not by whatever labels a model wrote.
type DraftOptionsProvider func(ctx context.Context, tenantID, taskID uuid.UUID) []Option

// TaskOfJob maps the job carrying an agent's run to the task the run is
// working. Installed by the agents app.
type TaskOfJob func(ctx context.Context, tenantID, jobID uuid.UUID) (taskID uuid.UUID, ok bool)

var (
	draftMu   sync.RWMutex
	providers []DraftOptionsProvider
	taskOfJob TaskOfJob
)

// OnDraftOptions registers a provider.
func OnDraftOptions(p DraftOptionsProvider) {
	draftMu.Lock()
	defer draftMu.Unlock()
	providers = append(providers, p)
}

// SetTaskOfJob installs the agents app's job-to-task lookup.
func SetTaskOfJob(f TaskOfJob) {
	draftMu.Lock()
	defer draftMu.Unlock()
	taskOfJob = f
}

// DraftOptions returns the fixed choices for a decision card being
// drafted in the run that jobID carries, or nil when no app has fixed
// them. Called by the cards app when an agent creates a decision.
func DraftOptions(ctx context.Context, tenantID, jobID uuid.UUID) []Option {
	draftMu.RLock()
	lookup := taskOfJob
	ps := append([]DraftOptionsProvider(nil), providers...)
	draftMu.RUnlock()
	if lookup == nil || len(ps) == 0 {
		return nil
	}
	taskID, ok := lookup(ctx, tenantID, jobID)
	if !ok {
		return nil
	}
	for _, p := range ps {
		if opts := p(ctx, tenantID, taskID); len(opts) > 0 {
			return opts
		}
	}
	return nil
}
