package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// JobUpdateNothing is what update_job says on both surfaces when a call
// names nothing to change.
const JobUpdateNothing = "Provide description, skill_name, policy, cron_expr, or delete=true."

// Empty reports whether an update changes nothing.
func (in UpdateInput) Empty() bool {
	return in.Description == nil && in.SkillName == nil && in.Policy == nil && in.Scope == nil && in.CronExpr == nil
}

// JobScheduleError is a schedule change refused for a reason the caller
// can act on. Both update_job handlers show its text as the tool result.
type JobScheduleError struct{ Reason string }

func (e *JobScheduleError) Error() string { return e.Reason }

// JobScheduleRefusal returns the text to show for a refused schedule
// change, and false when err is some other failure.
func JobScheduleRefusal(err error) (string, bool) {
	var se *JobScheduleError
	if errors.As(err, &se) {
		return se.Reason, true
	}
	return "", false
}

// errAgentJob refuses the generic job tools on a row the agents app
// owns. Such a row carries the tool policy its run is held to and the
// link to its run or schedule; editing or deleting it here would go
// round the agent's own checks and its version history.
var errAgentJob = &JobScheduleError{Reason: "This job belongs to an agent, so update_job can't change or delete it. " +
	"Use update_agent_schedule for a schedule, update_trigger_binding for a schedule trigger, and update_agent for the agent itself."}

// refuseAgentJob returns errAgentJob for an agent's schedule or run.
func refuseAgentJob(job *models.Job) error {
	if job != nil && (job.JobType == models.JobTypeAgentTask || job.JobType == models.JobTypeAgentCron ||
		job.JobType == models.JobTypeTriggerSchedule) {
		return errAgentJob
	}
	return nil
}

// reschedule applies UpdateInput.CronExpr: the job's next run is worked
// out from now in its own timezone, and a job that was parked because its
// old expression could not be read is put back in the schedule.
func (s *JobService) reschedule(ctx context.Context, c *Caller, jobID uuid.UUID, cronExpr *string) error {
	if cronExpr == nil {
		return nil
	}
	job, err := models.GetJob(ctx, s.pool, c.TenantID, jobID)
	if err != nil {
		return fmt.Errorf("loading job to reschedule: %w", err)
	}
	if job == nil {
		return ErrNotFound
	}
	next, err := models.NextCronRun(*cronExpr, job.Timezone, time.Now())
	if err != nil {
		return &JobScheduleError{Reason: fmt.Sprintf("Invalid cron expression %q: %v", *cronExpr, err)}
	}
	err = models.RescheduleJob(ctx, s.pool, c.TenantID, jobID, *cronExpr, next)
	switch {
	case errors.Is(err, models.ErrJobNotFound):
		return ErrNotFound
	case errors.Is(err, models.ErrJobNotReschedulable):
		return &JobScheduleError{Reason: "This job's schedule can't be changed with update_job: it is a one-time job, one of Kit's own, or an agent's (use update_agent_schedule)."}
	case err != nil:
		return fmt.Errorf("rescheduling job: %w", err)
	}
	return nil
}

// policyField returns the JSON-schema fragment describing the optional
// job policy object. Kept as a nested object schema so MCP clients and
// the agent's tool catalogue see the field exists, but the full
// design guidance (when to allow-list vs force-gate vs pin) lives in
// the `creating-jobs` builtin skill to avoid bloating every agent
// turn's system prompt.
func policyField() map[string]any {
	return map[string]any{
		"type":        "object",
		"description": "Optional capability manifest constraining the scheduled agent. See the `creating-jobs` skill for full design guidance, examples, and gotchas.",
		"properties": map[string]any{
			"allowed_tools": map[string]any{
				"type":        "array",
				"description": "If present, only these tool names plus agent-infrastructure (load_skill, etc.) may run. Omit for no restriction; [] for infrastructure-only.",
				"items":       map[string]any{"type": "string"},
			},
			"force_gate": map[string]any{
				"type":        "array",
				"description": "Tool names that always route through an approval card at fire time, even if the agent omitted require_approval.",
				"items":       map[string]any{"type": "string"},
			},
			"pinned_args": map[string]any{
				"type":                 "object",
				"description":          "Map of tool_name → {arg_key: fixed_value}. Pinned values override whatever the agent supplied before the gate check.",
				"additionalProperties": map[string]any{"type": "object"},
			},
		},
	}
}
