package agents

// Ending a run from outside the model's own finish_task_run: the runner's
// fallbacks, the sweeps, and an admin taking the agent's tools or the
// agent itself away. Every path here ends the run first, then says why on
// the task, then queues the follow-up run if a wake arrived meanwhile.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// writeTimeout bounds the writes that record how a run ended. They run on
// a context detached from the request or scheduler context that drove the
// run, so a shutdown that cancels that context can't leave the run marked
// live with nobody working it.
const writeTimeout = 30 * time.Second

// detached returns a context that outlives ctx's cancellation, for a
// bounded time.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
}

// endWithNote ends a live run, leaves a comment on its task saying what
// happened and blocks the task, then queues any follow-up and brings the
// Slack status reactions into line. It reports false, and writes nothing,
// when something else had already ended the run.
func (s *AgentService) endWithNote(ctx context.Context, r *Run, status, summary, errText, note, reason string) (bool, error) {
	ended, err := s.endWithNoteQuiet(ctx, r, status, summary, errText, note, reason)
	if ended && r.TaskID != nil {
		s.reflectOutcome(ctx, r.TenantID, *r.TaskID)
	}
	return ended, err
}

// endWithNoteQuiet is endWithNote without the Slack reactions, for the
// runner, which reflects the outcome itself once the stretch is over.
func (s *AgentService) endWithNoteQuiet(ctx context.Context, r *Run, status, summary, errText, note, reason string) (bool, error) {
	ended, err := endRun(ctx, s.pool, r.TenantID, r.ID, status, summary, errText)
	if err != nil || !ended {
		return false, err
	}
	if r.TaskID != nil {
		s.noteAndBlock(ctx, r.TenantID, r.AgentUserID, *r.TaskID, note, reason)
	}
	s.followUp(ctx, r)
	return true, nil
}

// followUp queues the run that a wake asked for while r held its task's
// live slot: a teammate's comment, or the task being handed to another
// agent. Call it once r has ended and its task has been updated. Best
// effort, like the wake hook it stands in for.
func (s *AgentService) followUp(ctx context.Context, r *Run) {
	if r.TaskID == nil {
		return
	}
	pending, by, err := takeWake(ctx, s.pool, r.TenantID, r.ID)
	if err != nil || !pending {
		if err != nil {
			slog.Error("agent follow-up: taking wake", "run_id", r.ID, "error", err)
		}
		return
	}
	t, err := task.Service().GetUnscoped(ctx, r.TenantID, *r.TaskID)
	if err != nil {
		slog.Error("agent follow-up: loading task", "run_id", r.ID, "error", err)
		return
	}
	if task.IsClosed(t.Status) || t.AssigneeUserID == nil {
		return
	}
	trigger := TriggerComment
	if *t.AssigneeUserID != r.AgentUserID {
		trigger = TriggerTask // it changed hands while r was working
	}
	if by == nil {
		by = &r.AgentUserID
	}
	if err := s.wake(ctx, t, trigger, *by); err != nil {
		slog.Error("agent follow-up: queuing run", "run_id", r.ID, "task_id", t.ID, "error", err)
	}
}

// FailStuckRuns fails runs that have been 'running' since before the
// cutoff. A run only stays running while a scheduler is inside it, so one
// that old was cut off: Kit was killed mid-run and nothing came back for
// it. Without this it would hold its task's live slot forever and swallow
// every later wake.
//
// olderThan is measured on the database's clock, which is the one that
// stamped the claim: this process's clock can disagree with it.
func (s *AgentService) FailStuckRuns(ctx context.Context, tenantID uuid.UUID, olderThan time.Duration) (int, error) {
	ctx = markInfra(ctx) // cut off: says nothing about the work
	runs, err := stuckRuns(ctx, s.pool, tenantID, olderThan)
	if err != nil {
		return 0, err
	}
	failed := 0
	for i := range runs {
		r := &runs[i]
		why := interruptedText
		ended, err := s.endWithNote(ctx, r, StatusFailed, "", why,
			s.agentName(ctx, r)+" could not finish this task: "+why, "Agent run failed")
		if err != nil {
			return failed, fmt.Errorf("failing stuck run %s: %w", r.ID, err)
		}
		if !ended {
			continue
		}
		failed++
		if r.JobID != nil {
			if _, err := models.ReleaseAgentTaskJob(ctx, s.pool, tenantID, *r.JobID, nil, &why); err != nil {
				slog.Error("releasing stuck run's job", "run_id", r.ID, "error", err)
			}
		}
	}
	return failed, nil
}

// interruptedText is the error on a run that was cut off mid-flight.
const interruptedText = "the run was interrupted (Kit restarted while it was working)"

// agentName returns the agent's name for a note, or a stand-in.
func (s *AgentService) agentName(ctx context.Context, r *Run) string {
	if a, err := getAgent(ctx, s.pool, r.TenantID, r.AgentUserID); err == nil && a != nil {
		return a.Name
	}
	return "The agent"
}

// withdraw is what happens to an agent's outstanding work when an admin
// takes something away from it. It cancels the agent's pending cards (all
// of them, or only those calling tool) and ends the runs that were waiting
// on one, telling each task why. With endLive it ends every live run, not
// only the waiting ones: a deleted agent can't finish anything.
//
// Cards are cancelled across all the agent's jobs, not just live runs: a
// card it drafted can still be pending after the run that made it ended.
func (s *AgentService) withdraw(ctx context.Context, a *Agent, tool, why string, endLive bool) error {
	jobs, err := agentJobIDs(ctx, s.pool, a.TenantID, a.UserID)
	if err != nil {
		return err
	}
	lostCard, _, err := cards.CancelPendingForJobs(ctx, a.TenantID, jobs, tool)
	if err != nil {
		return err
	}
	live, err := liveRunsForAgent(ctx, s.pool, a.TenantID, a.UserID)
	if err != nil {
		return err
	}
	for i := range live {
		r := &live[i]
		waitingOnLost := r.Status == StatusWaitingDecision && r.JobID != nil && slices.Contains(lostCard, *r.JobID)
		if !endLive && !waitingOnLost {
			continue
		}
		if _, err := s.endWithNote(ctx, r, StatusFailed, "", why,
			fmt.Sprintf("%s stopped working on this task: %s.", a.Name, why), "Agent stopped: "+why); err != nil {
			return err
		}
	}
	return nil
}

// refreshLivePolicies rewrites the tool policy on the jobs of an agent's
// live runs from its grants as they stand now. A run carries its policy on
// its job (that is what the registry and the approval path read), so
// without this a grant or revoke would only reach the next run.
func (s *AgentService) refreshLivePolicies(ctx context.Context, a *Agent) error {
	granted, err := listGrantedTools(ctx, s.pool, a.TenantID, a.UserID)
	if err != nil {
		return err
	}
	live, err := liveRunsForAgent(ctx, s.pool, a.TenantID, a.UserID)
	if err != nil {
		return err
	}
	for _, r := range live {
		if r.JobID == nil {
			continue
		}
		job, err := models.GetJob(ctx, s.pool, a.TenantID, *r.JobID)
		if err != nil || job == nil {
			continue
		}
		var cfg runJobConfig
		if err := json.Unmarshal(job.Config, &cfg); err != nil {
			return fmt.Errorf("parsing run config: %w", err)
		}
		config, err := models.SetConfigPolicy(job.Config, cfg.policy(granted))
		if err != nil {
			return fmt.Errorf("encoding run policy: %w", err)
		}
		if err := models.SetAgentTaskJobConfig(ctx, s.pool, a.TenantID, job.ID, config); err != nil {
			return err
		}
	}
	return nil
}

// onCardAnswered is cards.AgentAnswerHook: a person answered a card an
// agent drafted. The answer is written on the run's task as a comment by
// that person, so it reaches the agent by the same rules as any comment:
// it wakes the agent if the task is still on its desk, and is in the log
// for whoever reads the task next.
func (s *AgentService) onCardAnswered(ctx context.Context, c *services.Caller, a cards.AgentCardAnswer) {
	run, err := getRunByJob(ctx, s.pool, c.TenantID, a.JobID)
	if err != nil || run == nil || run.TaskID == nil {
		if err != nil {
			slog.Error("agent card answered: loading run", "job_id", a.JobID, "error", err)
		}
		return
	}
	text := fmt.Sprintf("Answered %q: %s.", a.CardTitle, a.OptionLabel)
	if a.ToolName != "" {
		text += fmt.Sprintf("\n\nThat ran `%s`, which returned:\n%s", a.ToolName, a.ToolResult)
	}
	if err := task.Service().AddCommentAnswering(ctx, c, *run.TaskID, text); err != nil {
		slog.Error("agent card answered: commenting", "task_id", *run.TaskID, "error", err)
	}
	// The app whose code opened this task, if one did, acts on the answer
	// itself: a decision the agent drafted never carries an internal tool.
	agenthooks.DraftAnswered(ctx, agenthooks.DraftAnswer{
		TenantID: c.TenantID, TaskID: *run.TaskID,
		OptionID: a.OptionID, OptionLabel: a.OptionLabel, AnsweredBy: c.UserID,
	})
}
