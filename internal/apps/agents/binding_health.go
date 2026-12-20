package agents

// Telling people when a trigger binding has stopped working: nobody
// watches a log, and a binding whose runs fail every fifteen minutes
// looks, from the outside, exactly like one with nothing to do. A run's
// source is the binding that opened its task (app_tasks.trigger_binding_id).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/models"
)

// failuresBeforeAlert is how many runs in a row must fail, for one
// binding and one person, before admins are told.
const failuresBeforeAlert = 3

func init() { agenthooks.SetNotifier(notify) }

// notify files a briefing card: for one person, or for the admins.
func notify(ctx context.Context, n agenthooks.Notice) error {
	svc := cards.ServiceForGating()
	if svc == nil {
		return errors.New("cards app not initialised")
	}
	in := cards.CardCreateInput{
		Kind: cards.CardKindBriefing, Title: n.Title, Body: n.Body,
		Briefing: &cards.BriefingCreateInput{Severity: cards.BriefingSeverityNotable},
	}
	if n.User != nil {
		in.UserScopes = []uuid.UUID{*n.User}
	} else {
		in.RoleScopes = []string{models.RoleAdmin}
	}
	if _, err := svc.CreateSystemBriefing(ctx, n.TenantID, in); err != nil {
		return fmt.Errorf("filing a notice: %w", err)
	}
	return nil
}

// tellAdmins files a notice for the admins and logs if it can't.
func tellAdmins(ctx context.Context, tenantID uuid.UUID, title, body string) {
	if err := notify(ctx, agenthooks.Notice{TenantID: tenantID, Title: title, Body: body}); err != nil {
		slog.Error("telling admins about an agent", "tenant_id", tenantID, "title", title, "error", err)
	}
}

// isInfraError reports whether a run's error says nothing about the work
// it was given: the model API was unreachable, overloaded or erroring, a
// key was refused or resting, or the run was cut off. Anything else (a
// 400 from the Messages API, an error a tool returned) is the work's
// own failure, and counts against it.
func isInfraError(err error) bool {
	var apiErr *anthropic.APIError
	var netErr net.Error
	var keyRejected *anthropic.KeyRejectedError
	var keyDenied *anthropic.KeyPermissionError
	switch {
	case err == nil:
		return false
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return true
	case anthropic.IsCoolingDown(err), errors.As(err, &keyRejected), errors.As(err, &keyDenied):
		return true
	case errors.As(err, &apiErr):
		c := apiErr.StatusCode
		return c >= 500 || c == http.StatusTooManyRequests || c == http.StatusRequestTimeout ||
			c == http.StatusUnauthorized || c == http.StatusForbidden
	}
	return errors.As(err, &netErr)
}

// runOutcome is how a run ended, for the kind of the binding that opened
// its task. infra is true when the loop returned an error or was cut off:
// the run failed for a reason that says nothing about the work it was
// given.
func runOutcome(status string, infra bool) agenthooks.Outcome {
	switch {
	case status == StatusCompleted:
		return agenthooks.OutcomeCompleted
	case status == StatusStoppedLimit:
		return agenthooks.OutcomeLimit
	case infra || status != StatusFailed:
		return agenthooks.OutcomeInfra
	}
	return agenthooks.OutcomeFailed
}

// alertIfFailing tells admins, once, when the runs on the tasks one
// binding opened (for one person, or with no subject) have just failed
// failuresBeforeAlert times in a row. "Once" needs no flag: the notice goes
// out when the streak is exactly that long, a longer streak has already
// been reported, and a run that works ends the streak.
func (s *AgentService) alertIfFailing(ctx context.Context, run *Run, b *TriggerBinding) {
	rows, err := s.pool.Query(ctx, `
		SELECT r.status FROM agent_runs r
		JOIN app_tasks t ON t.tenant_id = r.tenant_id AND t.id = r.task_id
		WHERE r.tenant_id = $1 AND t.trigger_binding_id = $2 AND r.on_behalf_of IS NOT DISTINCT FROM $3
		  AND r.status IN ('completed', 'failed', 'stopped_limit')
		ORDER BY r.created_at DESC, r.id DESC LIMIT $4`,
		run.TenantID, b.ID, run.OnBehalfOf, failuresBeforeAlert+1)
	if err != nil {
		slog.Warn("checking a binding's recent runs", "run_id", run.ID, "error", err)
		return
	}
	statuses, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(statuses) < failuresBeforeAlert {
		return
	}
	for i, st := range statuses {
		if (i < failuresBeforeAlert) != (st == StatusFailed) {
			return // not failing, or failing for longer and already reported
		}
	}
	name := "an agent"
	if a, _ := getAgent(ctx, s.pool, run.TenantID, run.AgentUserID); a != nil {
		name = a.Name
	}
	who := ""
	if run.OnBehalfOf != nil {
		if u, _ := models.GetUserByID(ctx, s.pool, run.TenantID, *run.OnBehalfOf); u != nil && u.DisplayName != nil {
			who = " for " + *u.DisplayName
		}
	}
	tellAdmins(ctx, run.TenantID, name+" keeps failing",
		fmt.Sprintf("%s has failed %d times in a row on tasks from its %s trigger%s. It keeps trying, and you will not be told again until it has worked once. "+
			"The reason is on its runs: Admin, Agents, %s, Runs in the web console, or list_agent_runs.",
			name, failuresBeforeAlert, b.Kind, who, name))
}

// anySkippedBudgetSince reports whether a binding's tasks already have a
// skipped_budget run since a point in time, so a binding that polls every
// few minutes records running out of budget once a day, not once a poll.
func anySkippedBudgetSince(ctx context.Context, q querier, tenantID, bindingID uuid.UUID, since time.Time) bool {
	var ok bool
	err := q.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM agent_runs r
			JOIN app_tasks t ON t.tenant_id = r.tenant_id AND t.id = r.task_id
			WHERE r.tenant_id = $1 AND t.trigger_binding_id = $2 AND r.status = 'skipped_budget'
			  AND r.created_at >= $3)`, tenantID, bindingID, since).Scan(&ok)
	return err == nil && ok
}

// runBindingID is the binding that opened the task a run is working, or
// nil when the run is not on such a task.
func runBindingID(ctx context.Context, q querier, r *Run) *uuid.UUID {
	if r.TaskID == nil {
		return nil
	}
	var id *uuid.UUID
	err := q.QueryRow(ctx, `SELECT trigger_binding_id FROM app_tasks WHERE tenant_id = $1 AND id = $2`,
		r.TenantID, *r.TaskID).Scan(&id)
	if err != nil {
		return nil
	}
	return id
}
