package agents

// Telling people when a schedule has stopped working: nobody watches a
// log, and a schedule that fails every fifteen minutes looks, from the
// outside, exactly like one with nothing to do.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/models"
)

// failuresBeforeAlert is how many runs in a row must fail, for one
// schedule and one person, before admins are told.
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
		slog.Error("telling admins about an agent schedule", "tenant_id", tenantID, "title", title, "error", err)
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

// cronOutcome is how a scheduled run ended, for its subject set. infra is
// true when the loop returned an error or was cut off: the run failed for
// a reason that says nothing about the work it was given.
func cronOutcome(status string, infra bool) agenthooks.Outcome {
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

// alertIfFailing tells admins, once, when a schedule's runs (for one
// person, or its single run) have just failed failuresBeforeAlert times
// in a row. "Once" needs no flag: the notice goes out when the streak is
// exactly that long, a longer streak has already been reported, and a
// run that works ends the streak.
func (a *AgentsApp) alertIfFailing(ctx context.Context, rc *runCtx) {
	if rc == nil || rc.run == nil || rc.run.ScheduleJobID == nil {
		return
	}
	rows, err := a.pool.Query(ctx, `
		SELECT status FROM agent_runs
		WHERE tenant_id = $1 AND schedule_job_id = $2 AND on_behalf_of IS NOT DISTINCT FROM $3
		  AND status IN ('completed', 'failed', 'stopped_limit')
		ORDER BY created_at DESC, id DESC LIMIT $4`,
		rc.tenant.ID, *rc.run.ScheduleJobID, rc.run.OnBehalfOf, failuresBeforeAlert+1)
	if err != nil {
		slog.Warn("checking a schedule's recent runs", "run_id", rc.run.ID, "error", err)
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
	name := "its schedule"
	if sched, _ := models.GetJob(ctx, a.pool, rc.tenant.ID, *rc.run.ScheduleJobID); sched != nil {
		name = fmt.Sprintf("its schedule %q", sched.Description)
	}
	who := ""
	if rc.run.OnBehalfOf != nil {
		who = " for " + a.userName(ctx, rc.tenant.ID, rc.run.OnBehalfOf)
	}
	tellAdmins(ctx, rc.tenant.ID, rc.agent.Name+" keeps failing",
		fmt.Sprintf("%s has failed %d times in a row on %s%s. It keeps trying, less often, and you will not be told again until it has worked once. "+
			"The reason is on its runs: Admin, Agents, %s, Runs in the web console, or list_agent_runs.",
			rc.agent.Name, failuresBeforeAlert, name, who, rc.agent.Name))
}

// failOrphanedQueued ends a queued run whose job is gone. Nothing would
// ever start it, and while it is live its schedule queues nothing more
// for that person.
func failOrphanedQueued(ctx context.Context, tx pgx.Tx, r *Run) (bool, error) {
	if r.Status != StatusQueued {
		return false, nil
	}
	tag, err := tx.Exec(ctx, `
		UPDATE agent_runs r SET status = 'failed', finished_at = now(),
			error = 'the job that was to start this run was lost, so it never ran'
		WHERE r.tenant_id = $1 AND r.id = $2 AND r.status = 'queued'
		  AND NOT EXISTS (SELECT 1 FROM jobs j
			WHERE j.tenant_id = r.tenant_id AND j.id = r.job_id AND j.status IN ('active', 'running'))`,
		r.TenantID, r.ID)
	if err != nil {
		return false, fmt.Errorf("ending a queued run with no job: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
