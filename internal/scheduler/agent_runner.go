// Package scheduler: agent_runner.go implements the JobRunner for
// job_type='agent' — the original user-created scheduled job type, where
// job.description is a Slack-style prompt that the LLM agent runs on
// behalf of the job's creator. The body of this file is the same dispatch
// the pre-refactor scheduler did inline; the extraction lets other
// job_types plug into the same claim loop without branching.
package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
)

// agentRunner handles job_type='agent'. It pins a reference to the parent
// Scheduler rather than re-passing pool/enc/agent everywhere so the
// pre-refactor call sites move across verbatim.
type agentRunner struct{ s *Scheduler }

func (r *agentRunner) JobType() string { return string(models.JobTypeAgent) }

func (r *agentRunner) Run(ctx context.Context, job *models.Job) error {
	r.s.executeAgentTask(ctx, *job)
	return nil
}

// executeAgentTask runs an agent job. Kept as a Scheduler method because
// it references s.pool/s.enc/s.agent and the old implementation lived in
// scheduler.go under the same receiver — minimal blast radius.
func (s *Scheduler) executeAgentTask(ctx context.Context, job models.Job) {
	slog.Info("executing scheduled job", "job_id", job.ID, "job_type", job.JobType, "description", job.Description)

	tenant, err := models.GetTenantByID(ctx, s.pool, job.TenantID)
	if err != nil || tenant == nil {
		slog.Error("looking up tenant for job", "job_id", job.ID, "error", err)
		s.recordAgentTaskError(ctx, job, "looking up tenant")
		return
	}

	botToken, err := s.enc.Decrypt(tenant.BotToken)
	if err != nil {
		slog.Error("decrypting bot token for job", "job_id", job.ID, "error", err)
		s.recordAgentTaskError(ctx, job, "decrypting bot token")
		return
	}
	slack := kitslack.NewClient(botToken)

	user, err := models.GetUserByID(ctx, s.pool, tenant.ID, job.CreatedBy)
	if err != nil || user == nil {
		slog.Error("looking up user for job", "job_id", job.ID, "error", err)
		s.recordAgentTaskError(ctx, job, "looking up user")
		return
	}

	// Session selection: resume an existing session when ResolveDecision
	// flagged this job (resume_session_id set), otherwise mint fresh.
	// The resume marker is consumed — a subsequent cron tick gets a fresh
	// session, not the previous workflow's context.
	var session *models.Session
	isResume := false
	if job.ResumeSessionID != nil {
		existing, err := models.GetSession(ctx, s.pool, tenant.ID, *job.ResumeSessionID)
		if err == nil && existing != nil {
			session = existing
			isResume = true
		} else if err != nil {
			slog.Warn("loading resume session for job, falling back to fresh", "job_id", job.ID, "error", err)
		}
		if err := models.ClearTaskResumeSession(ctx, s.pool, tenant.ID, job.ID, *job.ResumeSessionID); err != nil {
			slog.Warn("clearing resume_session_id", "job_id", job.ID, "error", err)
		}
	}
	if session == nil {
		threadTS := fmt.Sprintf("job-%s-%d", job.ID, time.Now().UnixMilli())
		created, err := models.CreateAgentSession(ctx, s.pool, tenant.ID, job.ChannelID, threadTS, user.ID, services.AgentLabel(job.Description))
		if err != nil {
			slog.Error("creating session for job", "job_id", job.ID, "error", err)
			s.recordAgentTaskError(ctx, job, "creating session")
			return
		}
		session = created
	}

	authorName := user.SlackUserID
	if user.DisplayName != nil && *user.DisplayName != "" {
		authorName = *user.DisplayName
	}
	policy, err := models.ParseConfigPolicy(job.Config)
	if err != nil {
		slog.Error("parsing job policy", "job_id", job.ID, "error", err)
		s.recordAgentTaskError(ctx, job, "parsing job policy")
		return
	}
	tc := &agent.JobContext{
		ID:            job.ID,
		Description:   job.Description,
		AuthorSlackID: user.SlackUserID,
		AuthorName:    authorName,
		Policy:        policy,
	}

	// On resume the full context is in session history (original prompt,
	// prior tool calls, the decision_resolved event). The fresh user
	// message only needs to nudge the agent to re-evaluate.
	userText := job.Description
	if job.SkillID != nil {
		skill, serr := models.GetSkill(ctx, s.pool, tenant.ID, *job.SkillID, false)
		if serr != nil || skill == nil {
			msg := fmt.Sprintf("loading skill %s", job.SkillID)
			slog.Error("loading skill for job", "job_id", job.ID, "skill_id", *job.SkillID, "error", serr)
			s.recordAgentTaskError(ctx, job, msg)
			return
		}
		userText = fmt.Sprintf(
			"Load the skill named %q (call load_skill with skill_id=%q) and follow its instructions.",
			skill.Name, skill.Name,
		)
	}
	if isResume {
		userText = "A decision you created has been resolved. Review the updated state and continue the workflow — either create any remaining decisions, produce your final output, or wait if other decisions are still pending."
	}

	var lastError *string
	if err := s.agent.Run(ctx, agent.RunInput{
		Slack:    slack,
		Tenant:   tenant,
		User:     user,
		Session:  session,
		Channel:  job.ChannelID,
		UserText: userText,
		Job:      tc,
		Model:    models.JobModelID(job.Model),
	}); err != nil {
		slog.Error("job agent run failed", "job_id", job.ID, "error", err)
		errStr := err.Error()
		lastError = &errStr
	}
	s.notifyJobOutcome(ctx, job, lastError)

	s.finishAgentJob(ctx, job, lastError)
}

// finishAgentJob does an agent job's post-run bookkeeping: a one-time job
// is completed, a recurring one gets its next run. Both writes are fenced
// on the claim the run was made under, and both put the job straight back
// in the queue when a decision it filed was answered while it ran.
func (s *Scheduler) finishAgentJob(ctx context.Context, job models.Job, lastError *string) {
	var (
		rel models.JobRelease
		err error
	)
	ctx, cancel := releaseCtx(ctx)
	defer cancel()
	if job.RunOnce {
		rel, err = models.CompleteTask(ctx, s.pool, job.TenantID, job.ID, job.ClaimToken, lastError)
	} else {
		nextRun, cronErr := models.NextCronRun(job.CronExpr, job.Timezone, time.Now())
		if cronErr != nil {
			// Left 'running', the row would be recovered and run again
			// every few minutes for as long as its cron stays broken.
			slog.Error("computing next run", "job_id", job.ID, "error", cronErr)
			rel, err = models.ParkJob(ctx, s.pool, job.TenantID, job.ID, job.ClaimToken,
				"cannot schedule the next run: "+cronErr.Error())
		} else {
			rel, err = models.UpdateJobAfterRun(ctx, s.pool, job.TenantID, job.ID, job.ClaimToken, nextRun, lastError)
		}
	}
	s.afterRelease(job, rel, err)
}

// afterRelease logs what a post-run write did and wakes the lanes when it
// requeued the job.
func (s *Scheduler) afterRelease(job models.Job, rel models.JobRelease, err error) {
	switch {
	case err != nil:
		slog.Error("recording job outcome", "job_id", job.ID, "error", err)
	case !rel.Applied:
		slog.Warn("job finished without its claim; leaving the row to its new owner", "job_id", job.ID)
	case rel.Requeued:
		slog.Info("job requeued to resume", "job_id", job.ID)
		s.Kick()
	default:
		slog.Info("job completed", "job_id", job.ID)
	}
}

// recordAgentTaskError handles the error-path bookkeeping for an agent
// job: tell the owner if it just started failing, mark the row completed (or
// advance next_run_at) so the scheduler doesn't spin on a broken row.
func (s *Scheduler) recordAgentTaskError(ctx context.Context, job models.Job, msg string) {
	s.notifyJobOutcome(ctx, job, &msg)
	s.finishAgentJob(ctx, job, &msg)
}
