package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// ScriptJobDefaults is what a surface knows that the arguments may
// leave out.
type ScriptJobDefaults struct {
	Timezone  string
	ChannelID string
}

// ScriptJobToolCall handles the create_job and update_job calls that
// concern a script job, for both tool surfaces. handled is false when
// the call is an ordinary agent job's, which the surface then handles as
// it always has. Nothing here calls a model.
func (s *ScriptService) ScriptJobToolCall(ctx context.Context, c *Caller, jobs *JobService, tool string, args map[string]any, d ScriptJobDefaults) (text string, handled bool, err error) {
	switch tool {
	case "create_job":
		if argStr(args, "script") == "" && argStr(args, "script_id") == "" {
			return "", false, nil
		}
		text, err = s.toolSchedule(ctx, c, jobs, args, d)
	case "update_job":
		text, handled, err = s.toolReschedule(ctx, c, jobs, args)
		if !handled {
			return "", false, nil
		}
	default:
		return "", false, nil
	}
	if err != nil {
		return "", true, errors.New(scriptToolError(err))
	}
	return text, true, nil
}

func (s *ScriptService) toolSchedule(ctx context.Context, c *Caller, jobs *JobService, args map[string]any, d ScriptJobDefaults) (string, error) {
	if argStr(args, "skill_name") != "" || args["policy"] != nil {
		return "", jobErrf("a script job runs a script, not an agent: leave out skill_name and policy")
	}
	in := ScheduleInput{
		Ref:         ScriptRef{ID: argStr(args, "script_id"), Name: argStr(args, "script"), Scope: argStr(args, "script_scope")},
		Output:      args["output"],
		Description: argStr(args, "description"),
		CronExpr:    argStr(args, "cron_expr"),
		Timezone:    d.Timezone,
		ChannelID:   argStr(args, "channel_id"),
		Scope:       argStr(args, "scope"),
	}
	if in.ChannelID == "" {
		in.ChannelID = d.ChannelID
	}
	if in.Timezone == "" {
		in.Timezone = "UTC"
	}
	if in.Description == "" {
		return "", jobErrf("description is required: a short label for the job")
	}
	if raw, has := args["script_args"]; has && raw != nil {
		obj, ok := raw.(map[string]any)
		if !ok {
			return "", jobErrf("script_args must be an object")
		}
		in.Args = obj
	}
	runAt := argStr(args, "run_at")
	switch {
	case in.CronExpr == "" && runAt == "":
		return "", jobErrf("provide either cron_expr (recurring) or run_at (one-time)")
	case in.CronExpr != "" && runAt != "":
		return "", jobErrf("provide cron_expr or run_at, not both")
	case runAt != "":
		t, err := parseRunAt(runAt, in.Timezone)
		if err != nil {
			return "", err
		}
		in.RunOnce, in.RunAt = true, &t
	}
	job, err := s.Schedule(ctx, c, jobs, in)
	if err != nil {
		if errors.Is(err, ErrForbidden) && c.AgentUser {
			return "", jobErrf("an agent cannot schedule a script; a person has to")
		}
		return "", err
	}
	label := "Next run"
	if in.RunOnce {
		label = "Runs at"
	}
	loc, _ := time.LoadLocation(in.Timezone)
	if loc == nil {
		loc = time.UTC
	}
	return fmt.Sprintf("Script job created (ID: %s). It runs the script's approved version with no model involved, as you. %s: %s (%s)",
		job.ID, label, job.NextRunAt.In(loc).Format("Mon Jan 2 3:04 PM"), in.Timezone), nil
}

func parseRunAt(s, tz string) (time.Time, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.Time{}, jobErrf("invalid timezone %q", tz)
	}
	t, err := time.ParseInLocation("2006-01-02T15:04:05", s, loc)
	if err != nil {
		t, err = time.ParseInLocation("2006-01-02T15:04", s, loc)
	}
	if err != nil {
		return time.Time{}, jobErrf("invalid run_at format; use ISO 8601 such as 2026-04-05T21:20:00")
	}
	if t.Before(time.Now()) {
		return time.Time{}, jobErrf("run_at must be in the future")
	}
	return t, nil
}

// toolReschedule handles update_job for a script job. A delete, and an
// update of a job that is not a script job, are left to the caller.
func (s *ScriptService) toolReschedule(ctx context.Context, c *Caller, jobs *JobService, args map[string]any) (string, bool, error) {
	jobID, err := uuid.Parse(argStr(args, "id"))
	if err != nil {
		return "", false, nil
	}
	if del, _ := args["delete"].(bool); del {
		return "", false, nil
	}
	job, err := jobs.canManage(ctx, c, jobID)
	if err != nil || job.JobType != models.JobTypeScript {
		if args["script_args"] != nil || args["output"] != nil {
			return "", true, jobErrf("script_args and output apply only to a script job you can manage")
		}
		return "", false, nil
	}
	if _, has := args["skill_name"]; has || args["policy"] != nil {
		return "", true, jobErrf("a script job runs a script, not an agent: skill_name and policy do not apply")
	}
	desc := argStr(args, "description")
	scriptArgs, hasArgs := args["script_args"].(map[string]any)
	if raw := args["script_args"]; raw != nil && !hasArgs {
		return "", true, jobErrf("script_args must be an object")
	}
	if desc == "" && !hasArgs && args["output"] == nil {
		return "", true, jobErrf("provide description, script_args, output, or delete=true")
	}
	if hasArgs || args["output"] != nil {
		if !hasArgs {
			scriptArgs = nil
		}
		if err := s.Reschedule(ctx, c, job, scriptArgs, args["output"]); err != nil {
			return "", true, err
		}
	}
	if desc != "" {
		if err := jobs.Update(ctx, c, jobID, UpdateInput{Description: &desc}); err != nil {
			return "", true, err
		}
	}
	return "Job updated.", true, nil
}
