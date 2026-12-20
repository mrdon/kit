package agents

// Collecting signals: what each run led to, written to agent_signals.
//
// Nothing on the run path writes a signal. A collector derives them from
// what is already recorded: the run row, its transcript, the cards it
// filed and its task's log. It has to run before the weekly prune takes
// the transcript and the job that links a run to its cards, so it runs
// hourly, again just before a prune, and before anything reads signals.
// Every insert is keyed on (run, kind, source), so collecting twice
// changes nothing.
//
// A run about one person (a subject) gets the kind of each signal and no
// detail text: the detail of such a run is that person's.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// signalBatch bounds how many finished runs one pass reads transcripts of.
const signalBatch = 500

// outcomeSlack is how long after a run's finish its own change to the
// task (blocking it, handing it on) may be stamped.
const outcomeSlack = "10 seconds"

// CollectSignals derives the signals a tenant's runs have earned since the
// last pass. Safe to call at any time and from several places at once.
func (s *AgentService) CollectSignals(ctx context.Context, tenantID uuid.UUID) error {
	if err := s.collectRunSignals(ctx, tenantID); err != nil {
		return err
	}
	for _, step := range []struct{ what, sql string }{
		{"card answers", collectCardsSQL},
		{"edited cards", collectEditedCardsSQL},
		{"task changes", collectTaskEventsSQL},
	} {
		if _, err := s.pool.Exec(ctx, step.sql, tenantID); err != nil {
			return fmt.Errorf("collecting signals from %s: %w", step.what, err)
		}
	}
	return nil
}

// collectRunSignals writes how each newly finished run ended and how many
// of its tool calls failed, then marks the run collected.
func (s *AgentService) collectRunSignals(ctx context.Context, tenantID uuid.UUID) error {
	rows, err := s.pool.Query(ctx, `SELECT `+runColumns+` FROM agent_runs
		WHERE tenant_id = $1 AND signals_at IS NULL
		  AND status NOT IN ('queued', 'running', 'waiting_decision')
		ORDER BY created_at LIMIT $2`, tenantID, signalBatch)
	if err != nil {
		return fmt.Errorf("listing runs to collect signals from: %w", err)
	}
	runs, err := collectRuns(rows)
	if err != nil || len(runs) == 0 {
		return err
	}
	ids := make([]uuid.UUID, 0, len(runs))
	for i := range runs {
		ids = append(ids, runs[i].ID)
	}
	if _, err := s.pool.Exec(ctx, collectOutcomesSQL, tenantID, ids); err != nil {
		return fmt.Errorf("collecting run outcomes: %w", err)
	}
	if _, err := s.pool.Exec(ctx, collectTaskOutcomesSQL, tenantID, ids); err != nil {
		return fmt.Errorf("collecting what runs did to their tasks: %w", err)
	}
	var errs []error
	for i := range runs {
		if err := s.collectToolErrors(ctx, &runs[i]); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE agent_runs SET signals_at = now() WHERE tenant_id = $1 AND id = ANY($2)`, tenantID, ids); err != nil {
		return fmt.Errorf("marking runs collected: %w", err)
	}
	return nil
}

// collectToolErrors counts the tool calls of a run that came back as an
// error, by tool. Only names and counts are kept, never what a tool said.
func (s *AgentService) collectToolErrors(ctx context.Context, r *Run) error {
	if r.SessionID == nil {
		return nil
	}
	events, err := models.GetSessionEvents(ctx, s.pool, r.TenantID, *r.SessionID)
	if err != nil {
		return fmt.Errorf("reading run %s for tool errors: %w", r.ID, err)
	}
	failed := toolErrorCounts(events)
	if len(failed) == 0 {
		return nil
	}
	names := make([]string, 0, len(failed))
	total := 0
	for name, n := range failed {
		names = append(names, fmt.Sprintf("%s ×%d", name, n))
		total += n
	}
	sort.Strings(names)
	detail := strings.Join(names, ", ")
	if r.OnBehalfOf != nil {
		// A tool name is whatever the model wrote, and in a run about a
		// person the model has read their mail.
		detail = ""
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO agent_signals (tenant_id, agent_user_id, run_id, kind, detail, quantity, occurred_at)
		VALUES ($1, $2, $3, $4, $5, $6, COALESCE($7, now()))
		ON CONFLICT (tenant_id, run_id, kind, source) DO NOTHING`,
		r.TenantID, r.AgentUserID, r.ID, services.SignalToolErrors, detail, total, r.FinishedAt)
	if err != nil {
		return fmt.Errorf("recording tool errors of run %s: %w", r.ID, err)
	}
	return nil
}

// toolErrorCounts reads a transcript and returns, per tool, how many of
// its calls were answered with an error (the loop writes those results as
// "Error: ...").
func toolErrorCounts(events []models.SessionEvent) map[string]int {
	type block struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		Name      string `json:"name"`
		ToolUseID string `json:"tool_use_id"`
		Content   any    `json:"content"`
	}
	names := map[string]string{}
	out := map[string]int{}
	for i := range events {
		e := &events[i]
		if e.EventType != models.EventTypeAssistantTurn && e.EventType != models.EventTypeToolResults {
			continue
		}
		var data struct {
			Content []block `json:"content"`
		}
		if json.Unmarshal(e.Data, &data) != nil {
			continue
		}
		for _, b := range data.Content {
			switch b.Type {
			case "tool_use":
				names[b.ID] = b.Name
			case "tool_result":
				if text, _ := b.Content.(string); strings.HasPrefix(text, "Error: ") {
					name := names[b.ToolUseID]
					if name == "" {
						name = "(unknown tool)"
					}
					out[name]++
				}
			}
		}
	}
	return out
}

// The collector's set-based steps. $1 is the tenant throughout.

// collectOutcomesSQL: how each run in $2 ended.
const collectOutcomesSQL = `
INSERT INTO agent_signals (tenant_id, agent_user_id, run_id, kind, detail, occurred_at)
SELECT r.tenant_id, r.agent_user_id, r.id,
	CASE r.status WHEN 'completed' THEN 'run_completed' WHEN 'stopped_limit' THEN 'turn_limit'
		WHEN 'failed' THEN 'run_failed' ELSE r.status END,
	CASE WHEN r.on_behalf_of IS NULL AND r.status = 'failed' THEN left(r.error, 200) ELSE '' END,
	COALESCE(r.finished_at, r.created_at)
FROM agent_runs r
WHERE r.tenant_id = $1 AND r.id = ANY($2)
ON CONFLICT (tenant_id, run_id, kind, source) DO NOTHING`

// collectTaskOutcomesSQL: a completed run in $2 that left its task
// blocked for a person, or handed it to someone else. Both are changes
// the agent itself made to the task as the run ended.
const collectTaskOutcomesSQL = `
INSERT INTO agent_signals (tenant_id, agent_user_id, run_id, kind, occurred_at)
SELECT DISTINCT ON (r.id, e.event_type) r.tenant_id, r.agent_user_id, r.id,
	CASE e.event_type WHEN 'status_change' THEN 'run_blocked' ELSE 'run_handed_off' END,
	e.created_at
FROM agent_runs r
JOIN app_task_events e ON e.tenant_id = r.tenant_id AND e.task_id = r.task_id
	AND e.author_id = r.agent_user_id
	AND e.created_at >= COALESCE(r.started_at, r.created_at)
	AND e.created_at <= r.finished_at + interval '` + outcomeSlack + `'
	AND ((e.event_type = 'status_change' AND e.new_value = 'blocked')
	  OR (e.event_type = 'assignee_change' AND COALESCE(e.new_value, '') NOT IN ('', r.agent_user_id::text)))
WHERE r.tenant_id = $1 AND r.id = ANY($2) AND r.status = 'completed'
ORDER BY r.id, e.event_type, e.created_at
ON CONFLICT (tenant_id, run_id, kind, source) DO NOTHING`

// collectCardsSQL: what people did with the cards runs filed. An approval
// (gate) card is approved, declined, or withdrawn unanswered; a draft is
// sorted by the option chosen, by its id or label, since a draft's
// options are whatever its author wrote.
const collectCardsSQL = `
INSERT INTO agent_signals (tenant_id, agent_user_id, run_id, kind, source, detail, occurred_at)
SELECT r.tenant_id, r.agent_user_id, r.id,
	CASE
		WHEN d.is_gate_artifact AND c.state = 'cancelled' AND r.error = 'approval expired' THEN 'gate_expired'
		WHEN d.is_gate_artifact AND c.state = 'cancelled' THEN 'gate_cancelled'
		WHEN d.is_gate_artifact AND d.resolved_option_id = 'approve' THEN 'gate_approved'
		WHEN d.is_gate_artifact THEN 'gate_declined'
		WHEN lower(COALESCE(d.resolved_option_id, '') || ' ' || COALESCE(o.label, '')) ~ '\y(approve|approved|accept|yes|ok|looks good)\y' THEN 'draft_approved'
		WHEN lower(COALESCE(d.resolved_option_id, '') || ' ' || COALESCE(o.label, '')) ~ '\y(decline|declined|reject|skip|no|discard|cancel)\y' THEN 'draft_declined'
		ELSE 'draft_answered'
	END,
	c.id::text,
	CASE WHEN r.on_behalf_of IS NOT NULL THEN ''
		WHEN d.is_gate_artifact THEN left(c.title, 160)
		ELSE left(c.title || ' → ' || COALESCE(o.label, d.resolved_option_id, ''), 200) END,
	COALESCE(c.terminal_at, c.updated_at)
FROM app_card_decisions d
JOIN app_cards c ON c.id = d.card_id AND c.tenant_id = d.tenant_id
JOIN agent_runs r ON r.tenant_id = d.tenant_id
	AND (r.session_id = d.origin_session_id OR r.job_id = d.origin_job_id)
LEFT JOIN app_card_decision_options o ON o.tenant_id = d.tenant_id AND o.card_id = d.card_id
	AND o.option_id = d.resolved_option_id
WHERE d.tenant_id = $1
	AND (c.state = 'resolved' OR (c.state = 'cancelled' AND d.is_gate_artifact))
ON CONFLICT (tenant_id, run_id, kind, source) DO NOTHING`

// collectEditedCardsSQL: a card whose option a person rewrote before it
// was answered (revise_decision_option).
const collectEditedCardsSQL = `
INSERT INTO agent_signals (tenant_id, agent_user_id, run_id, kind, source, detail, occurred_at)
SELECT r.tenant_id, r.agent_user_id, r.id, 'card_edited', c.id::text,
	CASE WHEN r.on_behalf_of IS NOT NULL THEN '' ELSE left(c.title, 160) END, d.revised_at
FROM app_card_decisions d
JOIN app_cards c ON c.id = d.card_id AND c.tenant_id = d.tenant_id
JOIN agent_runs r ON r.tenant_id = d.tenant_id
	AND (r.session_id = d.origin_session_id OR r.job_id = d.origin_job_id)
WHERE d.tenant_id = $1 AND d.revised_at IS NOT NULL AND c.state = 'resolved'
ON CONFLICT (tenant_id, run_id, kind, source) DO NOTHING`

// collectTaskEventsSQL: what people did to a task after an agent's run on
// it: cancelled it (with the reason they gave), reopened it once closed,
// or took it off the agent. Each belongs to the last run that had
// finished on the task by then. Only the last week of task events is
// looked at; the collector runs far more often than that.
const collectTaskEventsSQL = `
INSERT INTO agent_signals (tenant_id, agent_user_id, run_id, kind, source, detail, occurred_at)
SELECT r.tenant_id, r.agent_user_id, r.id, x.kind, e.id::text,
	CASE WHEN r.on_behalf_of IS NOT NULL OR x.kind <> 'task_cancelled' THEN '' ELSE COALESCE((
		SELECT left(n.content, 300) FROM app_task_events n
		WHERE n.tenant_id = e.tenant_id AND n.task_id = e.task_id AND n.event_type = 'comment'
		  AND n.author_id = e.author_id AND n.content LIKE 'Cancelled: %'
		  AND n.created_at >= e.created_at AND n.created_at <= e.created_at + interval '5 seconds'
		ORDER BY n.created_at LIMIT 1), '') END,
	e.created_at
FROM app_task_events e
JOIN LATERAL (
	SELECT r.id, r.tenant_id, r.agent_user_id, r.on_behalf_of FROM agent_runs r
	WHERE r.tenant_id = e.tenant_id AND r.task_id = e.task_id
	  AND r.status IN ('completed', 'stopped_limit', 'failed')
	  AND r.finished_at + interval '` + outcomeSlack + `' < e.created_at
	ORDER BY r.finished_at DESC LIMIT 1) r ON true
JOIN LATERAL (SELECT CASE
		WHEN e.event_type = 'status_change' AND e.new_value = 'cancelled' THEN 'task_cancelled'
		WHEN e.event_type = 'status_change' AND e.old_value IN ('done', 'cancelled')
			AND e.new_value NOT IN ('done', 'cancelled') THEN 'task_reopened'
		WHEN e.event_type = 'assignee_change' AND e.old_value = r.agent_user_id::text
			AND COALESCE(e.new_value, '') <> e.old_value THEN 'task_taken_back'
	END AS kind) x ON x.kind IS NOT NULL
WHERE e.tenant_id = $1 AND e.created_at > now() - interval '7 days'
	AND e.event_type IN ('status_change', 'assignee_change')
	AND NOT EXISTS (SELECT 1 FROM users u
		WHERE u.tenant_id = e.tenant_id AND u.id = e.author_id AND u.is_agent)
ON CONFLICT (tenant_id, run_id, kind, source) DO NOTHING`
