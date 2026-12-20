package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scripts"
	"github.com/mrdon/kit/internal/tools/approval"
)

// create_job and update_job for script jobs, on both tool surfaces.
//
// A script job runs on its own from then on: no person and no model is
// in the loop when it fires. So setting one up, or changing what it runs
// with or where its output goes, is gated on every call: the call files
// a decision card for the person who would own the job, and only their
// confirming it does anything. Kit writes the card from the request
// (script and approved version, arguments, schedule, where output goes,
// who asked), and when the card is confirmed it writes it again from the
// arguments it is about to act on and refuses a card that differs: what
// was confirmed is what was shown.
//
// Renaming or deleting a script job changes nothing it does and stays
// ungated. Ordinary agent jobs are untouched by any of this.

// ScriptJobDefaults is what a surface knows that the arguments may
// leave out.
type ScriptJobDefaults struct {
	// ChannelID is the Slack channel the request was made in, if any.
	ChannelID string
}

// ScriptJobPlan is the confirmation card for one script-job request.
type ScriptJobPlan struct {
	Title string
	Body  string
	// Args are what the card stores and replays: the request in
	// canonical form, with every default filled in.
	Args json.RawMessage
	// UserID is the one person the card is for: the job's owner.
	UserID uuid.UUID
}

// jobRequest is a create_job or update_job call that concerns a script
// job, read and checked.
type jobRequest struct {
	// rename is set for an update that only renames: no card.
	rename bool
	// create is set for create_job.
	create *ScheduleInput
	// update fields.
	job    *models.Job
	args   map[string]any
	output *ScriptOutput
	desc   string

	canon map[string]any
	// card writes the confirmation card's text for a requester.
	title string
	body  func(via string) string
}

// ScriptJobGate says whether a create_job or update_job call needs a
// confirmation card, and writes it. gated is false when the call is an
// ordinary job's, or only renames or deletes: no card. An error is a
// refusal, and is what the tool says.
func (s *ScriptService) ScriptJobGate(ctx context.Context, c *Caller, jobs *JobService, tool string, args map[string]any, d ScriptJobDefaults, via string) (plan ScriptJobPlan, gated bool, err error) {
	req, handled, err := s.readJobRequest(ctx, c, jobs, tool, args, d)
	if err != nil {
		return plan, true, errors.New(scriptToolError(err))
	}
	if !handled || req.rename {
		return plan, false, nil
	}
	canon, err := json.Marshal(req.canon)
	if err != nil {
		return plan, true, fmt.Errorf("encoding the request: %w", err)
	}
	return ScriptJobPlan{Title: req.title, Body: req.body(via), Args: canon, UserID: c.UserID}, true, nil
}

// ScriptJobToolCall carries out the create_job and update_job calls that
// concern a script job, for both tool surfaces. handled is false when
// the call is an ordinary agent job's, which the surface then handles as
// it always has. Anything but a rename needs the approval token of the
// card ScriptJobGate wrote for this exact request. Nothing here calls a
// model.
func (s *ScriptService) ScriptJobToolCall(ctx context.Context, c *Caller, jobs *JobService, tool string, args map[string]any, d ScriptJobDefaults) (text string, handled bool, err error) {
	req, handled, err := s.readJobRequest(ctx, c, jobs, tool, args, d)
	if !handled && err == nil {
		return "", false, nil
	}
	if err == nil {
		text, err = s.doJobRequest(ctx, c, jobs, req)
	}
	if err != nil {
		return "", true, errors.New(scriptToolError(err))
	}
	return text, true, nil
}

func (s *ScriptService) doJobRequest(ctx context.Context, c *Caller, jobs *JobService, req *jobRequest) (string, error) {
	if !req.rename {
		if err := s.checkJobCard(ctx, c, req); err != nil {
			return "", err
		}
	}
	if req.create != nil {
		in := *req.create
		job, err := s.Schedule(ctx, c, jobs, in)
		if err != nil {
			return "", err
		}
		label := "Next run"
		if in.RunOnce {
			label = "Runs at"
		}
		return fmt.Sprintf("Script job created (ID: %s). It runs the script's approved version with no model involved, as you. %s: %s (%s)",
			job.ID, label, job.NextRunAt.In(c.Location()).Format("Mon Jan 2 3:04 PM"), in.Timezone), nil
	}
	if req.args != nil || req.output != nil {
		if err := s.Reschedule(ctx, c, req.job, req.args, req.output); err != nil {
			return "", err
		}
	}
	if req.desc != "" {
		if err := jobs.Update(ctx, c, req.job.ID, UpdateInput{Description: &req.desc}); err != nil {
			return "", err
		}
	}
	return "Job updated.", nil
}

// checkJobCard requires the approval token of a confirmed card, and that
// the card says exactly what Kit writes for the request about to be
// carried out, as asked by the person carrying it out. A card someone
// else confirmed, a hand-made card, and a card whose text or arguments
// were changed all fail here.
func (s *ScriptService) checkJobCard(ctx context.Context, c *Caller, req *jobRequest) error {
	cardID, _, ok := approval.FromCtx(ctx)
	if !ok {
		return ErrScriptJobNeedsApproval
	}
	title, body, err := s.store.CardText(ctx, c.TenantID, cardID)
	if err != nil {
		return jobErrf("the confirmation card could not be read back")
	}
	for _, via := range []string{ViaChat, ViaMCP} {
		if strings.TrimSpace(title) == req.title && strings.TrimSpace(body) == strings.TrimSpace(req.body(via)) {
			return nil
		}
	}
	return jobErrf("the card does not match the request (it was changed, the script was approved again since, or someone other than the job's owner answered it). Ask again for a fresh card")
}

func (s *ScriptService) readJobRequest(ctx context.Context, c *Caller, jobs *JobService, tool string, args map[string]any, d ScriptJobDefaults) (*jobRequest, bool, error) {
	switch tool {
	case "create_job":
		if argStr(args, "script") == "" && argStr(args, "script_id") == "" {
			return nil, false, nil
		}
		req, err := s.readCreate(ctx, c, args, d)
		return req, true, err
	case "update_job":
		return s.readUpdate(ctx, c, jobs, args)
	}
	return nil, false, nil
}

func scriptArgsOf(args map[string]any) (map[string]any, bool, error) {
	raw, has := args["script_args"]
	if !has || raw == nil {
		return nil, false, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, false, jobErrf("script_args must be an object")
	}
	return obj, true, nil
}

// readCreate reads a create_job call that names a script, fills in every
// default, and checks all of it as the caller.
func (s *ScriptService) readCreate(ctx context.Context, c *Caller, args map[string]any, d ScriptJobDefaults) (*jobRequest, error) {
	if !scriptPerson(c) {
		return nil, jobErrf("an agent cannot schedule a script; a person has to")
	}
	if argStr(args, "skill_name") != "" || args["policy"] != nil {
		return nil, jobErrf("a script job runs a script, not an agent: leave out skill_name and policy")
	}
	in := ScheduleInput{
		Ref:         ScriptRef{ID: argStr(args, "script_id"), Name: argStr(args, "script"), Scope: argStr(args, "script_scope")},
		Description: scripts.OneLine(argStr(args, "description"), 200),
		CronExpr:    argStr(args, "cron_expr"),
		Timezone:    c.Timezone,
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
		return nil, jobErrf("description is required: a short label for the job")
	}
	var err error
	if in.Args, _, err = scriptArgsOf(args); err != nil {
		return nil, err
	}
	runAt := argStr(args, "run_at")
	if err := readWhen(&in, runAt); err != nil {
		return nil, err
	}
	t, r, err := s.jobScript(ctx, c, in.Ref, in.Args)
	if err != nil {
		return nil, err
	}
	if in.Output, err = s.jobOutput(ctx, c, args["output"], in.Description); err != nil {
		return nil, err
	}
	in.Ref = canonRef(t)
	when := fmt.Sprintf("on the schedule `%s` (%s), until someone stops it", in.CronExpr, in.Timezone)
	if in.RunOnce {
		when = fmt.Sprintf("once, at %s (%s)", runAt, in.Timezone)
	}
	card := jobCard{
		lead:   fmt.Sprintf("Set up a scheduled job named %q", in.Description),
		script: s.scriptLine(ctx, c, t, r), args: in.Args, when: when, output: *in.Output, owner: s.ownerLabel(ctx, c),
	}
	return &jobRequest{create: &in, canon: createCanon(in, runAt), title: "Schedule script " + t.name() + "?", body: card.body}, nil
}

// createCanon is a create_job request as the card stores it: every
// default filled in, and nothing the caller sent that Kit did not read.
func createCanon(in ScheduleInput, runAt string) map[string]any {
	canon := map[string]any{"description": in.Description, "output": in.Output}
	for k, v := range map[string]string{"cron_expr": in.CronExpr, "run_at": runAt, "channel_id": in.ChannelID, "scope": in.Scope,
		"script_id": in.Ref.ID, "script": in.Ref.Name, "script_scope": in.Ref.Scope} {
		if v != "" {
			canon[k] = v
		}
	}
	if in.Args != nil {
		canon["script_args"] = in.Args
	}
	return canon
}

// jobScript resolves the script a job runs and checks the arguments
// against its approved version.
func (s *ScriptService) jobScript(ctx context.Context, c *Caller, ref ScriptRef, args map[string]any) (*target, *runnable, error) {
	t, err := s.resolve(ctx, c, ref)
	if err != nil {
		return nil, nil, err
	}
	r, err := s.runnableFor(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	argsJSON, err := checkArgs(r.spec, args)
	if err != nil {
		return nil, nil, err
	}
	if err := scripts.CheckJSONText("script_args", argsJSON, true); err != nil {
		return nil, nil, argsErrf("%s", err)
	}
	return t, r, nil
}

// jobOutput reads an output routing, gives it its title, and checks the
// caller may send there.
func (s *ScriptService) jobOutput(ctx context.Context, c *Caller, raw any, description string) (*ScriptOutput, error) {
	out, err := parseScriptOutput(raw)
	if err != nil {
		return nil, err
	}
	// The title is fixed now: renaming the job later does not change
	// what its cards and tasks are called.
	if out.Title == "" && (out.To == OutputCard || out.To == OutputTask || out.To == OutputSlack) {
		out.Title = scripts.OneLine(description, 120)
	}
	for what, v := range map[string]string{"output.role": out.Role, "output.channel_id": out.ChannelID, "output.scope": out.Scope, "output.key": out.Key} {
		if err := scripts.CheckText(what, v, false); err != nil {
			return nil, jobErrf("%s", err)
		}
	}
	if err := s.CheckOutput(ctx, c, *out); err != nil {
		return nil, err
	}
	return out, nil
}

// readWhen reads a job's schedule: a cron expression or one time.
func readWhen(in *ScheduleInput, runAt string) error {
	switch {
	case in.CronExpr == "" && runAt == "":
		return jobErrf("provide either cron_expr (recurring) or run_at (one-time)")
	case in.CronExpr != "" && runAt != "":
		return jobErrf("provide cron_expr or run_at, not both")
	case runAt != "":
		t, err := parseRunAt(runAt, in.Timezone)
		if err != nil {
			return err
		}
		in.RunOnce, in.RunAt = true, &t
	default:
		if _, err := models.NextCronRun(in.CronExpr, in.Timezone, time.Now()); err != nil {
			return jobErrf("cron_expr %q is not a schedule Kit can read", scripts.OneLine(in.CronExpr, 60))
		}
	}
	return nil
}

func canonRef(t *target) ScriptRef {
	if t.Builtin != nil {
		return ScriptRef{Name: t.Builtin.Name, Scope: string(scripts.ScopeBuiltin)}
	}
	return ScriptRef{ID: t.Script.ID.String()}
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

// readUpdate reads update_job for a script job. A delete, and an update
// of a job that is not a script job, are left to the caller.
func (s *ScriptService) readUpdate(ctx context.Context, c *Caller, jobs *JobService, args map[string]any) (*jobRequest, bool, error) {
	jobID, err := uuid.Parse(argStr(args, "id"))
	if err != nil {
		return nil, false, nil
	}
	if del, _ := args["delete"].(bool); del {
		return nil, false, nil
	}
	job, err := jobs.canManage(ctx, c, jobID)
	if err != nil || job.JobType != models.JobTypeScript {
		if args["script_args"] != nil || args["output"] != nil {
			return nil, true, jobErrf("script_args and output apply only to a script job you can manage")
		}
		return nil, false, nil
	}
	if _, has := args["skill_name"]; has || args["policy"] != nil {
		return nil, true, jobErrf("a script job runs a script, not an agent: skill_name and policy do not apply")
	}
	// update_job's cron_expr is for ordinary agent jobs. A script job's
	// schedule was confirmed on a card by its owner; moving it here would
	// change when unattended code runs with no card at all.
	if args["cron_expr"] != nil {
		return nil, true, jobErrf("a script job's schedule can't be changed with update_job. Delete the job and create it again with the new schedule: that asks its owner to confirm, like any new script job")
	}
	req := &jobRequest{job: job, desc: scripts.OneLine(argStr(args, "description"), 200)}
	newArgs, hasArgs, err := scriptArgsOf(args)
	if err != nil {
		return nil, true, err
	}
	switch {
	case !hasArgs && args["output"] == nil && req.desc == "":
		return nil, true, jobErrf("provide description, script_args, output, or delete=true")
	case !hasArgs && args["output"] == nil:
		req.rename = true
		return req, true, nil
	}
	if err := ownsJob(c, job); err != nil {
		return nil, true, err
	}
	err = s.fillUpdate(ctx, c, req, newArgs, hasArgs, args["output"])
	return req, true, err
}

// fillUpdate works out what a script job would run with and send to
// after the change, checks it, and writes the card for it.
func (s *ScriptService) fillUpdate(ctx context.Context, c *Caller, req *jobRequest, newArgs map[string]any, hasArgs bool, rawOut any) error {
	job := req.job
	link, err := s.store.GetJob(ctx, c.TenantID, job.ID)
	if err != nil {
		return err
	}
	var runArgs map[string]any
	var out ScriptOutput
	if err := errors.Join(json.Unmarshal([]byte(link.Args), &runArgs), json.Unmarshal([]byte(link.Output), &out)); err != nil {
		return fmt.Errorf("reading the job: %w", err)
	}
	req.canon = map[string]any{"id": job.ID.String()}
	if hasArgs {
		if newArgs == nil {
			newArgs = map[string]any{}
		}
		req.args, runArgs = newArgs, newArgs
		req.canon["script_args"] = newArgs
	}
	t, r, err := s.jobScript(ctx, c, linkRef(link), runArgs)
	if err != nil {
		return err
	}
	if rawOut != nil {
		if req.output, err = s.jobOutput(ctx, c, rawOut, job.Description); err != nil {
			return err
		}
		out = *req.output
		req.canon["output"] = req.output
	}
	if req.desc != "" {
		req.canon["description"] = req.desc
	}
	when := fmt.Sprintf("on its schedule `%s` (%s)", job.CronExpr, job.Timezone)
	if job.RunOnce {
		when = "once, at " + job.NextRunAt.UTC().Format("2006-01-02 15:04Z")
	}
	lead := fmt.Sprintf("Change the scheduled job %q (ID %s)", scripts.OneLine(job.Description, 200), job.ID)
	if req.desc != "" {
		lead += fmt.Sprintf(", renaming it %q", req.desc)
	}
	card := jobCard{lead: lead, script: s.scriptLine(ctx, c, t, r), args: runArgs, when: when, output: out, owner: s.ownerLabel(ctx, c)}
	req.title, req.body = "Change scheduled script "+t.name()+"?", card.body
	return nil
}
