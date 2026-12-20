package agents

// The poll runner: each registered poll kind is one scheduled task in the
// function lane (no model call) that loops over the tenant's enabled
// bindings of that kind. A refused binding is not polled at all, so it
// fetches nothing and its kind's cursor stays where it was.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
)

// registerTriggerKinds puts every poll kind, registered now or later by
// any app, on the scheduler.
func (a *AgentsApp) registerTriggerKinds() {
	agenthooks.OnTriggerKind(func(k agenthooks.TriggerKind) {
		if k.Poll == nil {
			return
		}
		cron := k.PollCron
		if cron == "" {
			cron = agenthooks.DefaultPollCron
		}
		name := k.Name
		scheduler.RegisterScheduledTask(scheduler.ScheduledTask{
			Key:         "triggers.poll." + name,
			Description: "Poll " + name + " triggers",
			DefaultCron: cron,
			AppliesTo:   a.hasAgents,
			Run: func(ctx context.Context, job models.Job) error {
				return a.svc.PollKind(ctx, name, job.TenantID)
			},
		})
	})
}

// PollKind polls every enabled binding of one kind for a tenant. One
// binding's failure does not stop the others.
func (s *AgentService) PollKind(ctx context.Context, kindName string, tenantID uuid.UUID) error {
	kind, ok := agenthooks.TriggerKindByName(kindName)
	if !ok || kind.Poll == nil {
		return nil // the kind is not in this build
	}
	bindings, err := listBindings(ctx, s.pool, tenantID, kindName, nil, true)
	if err != nil {
		return err
	}
	var errs []error
	for i := range bindings {
		if err := s.pollBinding(ctx, kind, &bindings[i]); err != nil {
			errs = append(errs, fmt.Errorf("binding %s: %w", bindings[i].ID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *AgentService) pollBinding(ctx context.Context, kind agenthooks.TriggerKind, b *TriggerBinding) error {
	why, err := s.bindingRefusal(ctx, b, kind)
	if err != nil {
		return err
	}
	if why != "" {
		slog.Info("trigger binding refused", "binding_id", b.ID, "kind", b.Kind, "tenant_id", b.TenantID, "why", why)
		return markPolled(ctx, s.pool, b.TenantID, b.ID, bindingRefused, why)
	}
	var people []uuid.UUID
	if kind.Personal {
		if people, err = optedIn(ctx, s.pool, b.TenantID, b.ID); err != nil {
			return err
		}
		if people == nil {
			people = []uuid.UUID{} // a personal kind with nobody opted in sees none, not "everyone"
		}
	}
	// Settles that arise while the kind is inside Poll (a run refused at
	// once) wait until it returns, so a kind holding a lock across Open
	// is never called back into.
	q := &settleQueue{}
	var notes []string
	pollErr := kind.Poll(withSettleQueue(ctx, q), agenthooks.PollInput{
		Binding: b.hook(), People: people, Open: s.opener(kind, b, people, &notes),
	})
	q.flush(ctx)
	if pollErr != nil {
		_ = markPolled(ctx, s.pool, b.TenantID, b.ID, bindingError, pollErr.Error())
		return pollErr
	}
	return markPolled(ctx, s.pool, b.TenantID, b.ID, bindingOK, strings.Join(notes, "; "))
}

// bindingRefusal says why a binding may not run now, or "". It is the
// code-trigger check (the agent exists, is enabled and has the role) plus
// the untrusted-input guard.
func (s *AgentService) bindingRefusal(ctx context.Context, b *TriggerBinding, kind agenthooks.TriggerKind) (string, error) {
	roleID := b.RoleID
	if kind.Personal {
		roleID = uuid.Nil // its tasks are personal: the opt-in replaces the role
	}
	why, err := s.checkCodeTrigger(ctx, b.TenantID, b.AgentUserID, roleID)
	if err != nil || why != "" {
		return why, err
	}
	return s.untrustedRefusal(ctx, b.TenantID, b.AgentUserID, kind)
}

// opener is the Open function a poll gets: it opens a task for the
// binding's agent in its role, and holds the kind to its traits. A task
// about a person of a personal kind goes in that person's own role, not
// the binding's, which then only says who may edit the binding. Dedup keys
// are namespaced by binding, so two bindings of a kind never swallow each
// other's tasks.
func (s *AgentService) opener(kind agenthooks.TriggerKind, b *TriggerBinding, people []uuid.UUID, notes *[]string) func(context.Context, agenthooks.TaskSpec) (agenthooks.Opened, error) {
	return func(ctx context.Context, spec agenthooks.TaskSpec) (agenthooks.Opened, error) {
		if spec.Subject != nil {
			if !kind.SetsSubject {
				return agenthooks.Opened{}, fmt.Errorf("trigger kind %s may not put a subject on a task", kind.Name)
			}
			if kind.Personal && !slices.Contains(people, *spec.Subject) {
				return agenthooks.Opened{}, errors.New("that person has not opted in to this trigger")
			}
		}
		res, err := task.Service().OpenForAgent(ctx, task.AgentTask{
			TenantID: b.TenantID, App: strings.SplitN(kind.Name, ".", 2)[0],
			AgentUserID: b.AgentUserID, RoleID: b.RoleID,
			Title: spec.Title, Description: spec.Description, Priority: spec.Priority,
			DueDate: spec.DueDate, DedupKey: "trigger:" + b.ID.String() + ":" + spec.DedupKey,
			Subject: spec.Subject, BindingID: &b.ID, UntrustedInput: kind.UntrustedInput,
			Personal: kind.Personal && spec.Subject != nil,
		})
		out := agenthooks.Opened{Existed: res.Existed, Skipped: res.Skipped}
		if res.Skipped != "" && spec.Subject != nil {
			*notes = append(*notes, res.Skipped)
		}
		if res.Task != nil {
			out.TaskID = res.Task.ID
		}
		return out, err
	}
}
