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
)

const scriptJobDesc = "Name of an approved library script to run on this schedule instead of an agent prompt (see list_scripts). " +
	"The script runs in a sandbox with script_args, no model is called, and what it prints goes where output says. The job runs as you."

// scriptOutputField describes where a scheduled script's output goes.
func scriptOutputField() map[string]any {
	return map[string]any{
		"type": "object",
		"description": "For a script job: where each run's output goes. to is one of card (a decision card for you, or for a role), " +
			"slack (a post in channel_id, default the job's channel), task (a new task in a role) or memory (saved under key). " +
			"Delivery uses your own permissions.",
		"properties": map[string]any{
			"to":         field("string", "card, slack, task or memory."),
			"title":      field("string", "Title for the card or task. Defaults to the job's description."),
			"role":       field("string", "For card: the role whose members see it (default: only you). For task: the role that owns it (default: your primary role)."),
			"channel_id": field("string", "For slack: the channel to post in. Defaults to the job's channel."),
			"scope":      field("string", "For memory: user (default), tenant, or a role name."),
			"key":        field("string", "For memory: the key to save under, so each run replaces the last."),
		},
	}
}

// ErrScriptJob is returned for a script job that cannot be created or
// changed as asked.
var ErrScriptJob = errors.New("script job not saved")

func jobErrf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrScriptJob, fmt.Sprintf(format, args...))
}

// Script output destinations.
const (
	OutputCard   = "card"
	OutputSlack  = "slack"
	OutputTask   = "task"
	OutputMemory = "memory"
)

// ScriptOutput is where a scheduled script's output is delivered.
type ScriptOutput struct {
	To        string `json:"to"`
	Title     string `json:"title,omitempty"`
	Role      string `json:"role,omitempty"`
	ChannelID string `json:"channel_id,omitempty"`
	Scope     string `json:"scope,omitempty"`
	Key       string `json:"key,omitempty"`
}

// parseScriptOutput reads an output routing strictly: an unknown field
// or destination is an error, not something silently ignored.
func parseScriptOutput(raw any) (*ScriptOutput, error) {
	if raw == nil {
		return nil, jobErrf("output is required for a script job: where its output goes, e.g. {\"to\": \"card\"}")
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, jobErrf("output is not valid JSON")
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var out ScriptOutput
	if err := dec.Decode(&out); err != nil {
		return nil, jobErrf("output: %s", scripts.OneLine(err.Error(), 200))
	}
	switch out.To {
	case OutputCard, OutputSlack, OutputTask, OutputMemory:
	default:
		return nil, jobErrf("output.to must be card, slack, task or memory")
	}
	out.Title = scripts.OneLine(out.Title, 120)
	return &out, nil
}

// ScheduleInput is a create_job call that names a script.
type ScheduleInput struct {
	Ref         ScriptRef
	Args        map[string]any
	Output      any
	Description string
	CronExpr    string
	Timezone    string
	ChannelID   string
	Scope       string
	RunOnce     bool
	RunAt       *time.Time
}

// Schedule creates a job that runs a script on a schedule. People only:
// a named agent schedules nothing. The caller must be able to run the
// script, which must be approved now; the job then runs as the caller,
// and every run checks again that they still may.
func (s *ScriptService) Schedule(ctx context.Context, c *Caller, jobs *JobService, in ScheduleInput) (*models.Job, error) {
	if !scriptPerson(c) {
		return nil, ErrForbidden
	}
	t, err := s.resolve(ctx, c, in.Ref)
	if err != nil {
		return nil, err
	}
	r, err := s.runnableFor(ctx, t)
	if err != nil {
		return nil, err
	}
	argsJSON, err := checkArgs(r.spec, in.Args)
	if err != nil {
		return nil, err
	}
	out, err := parseScriptOutput(in.Output)
	if err != nil {
		return nil, err
	}
	if out.To == OutputSlack && out.ChannelID == "" && in.ChannelID == "" {
		return nil, jobErrf("output to slack needs a channel: set channel_id")
	}
	outJSON, _ := json.Marshal(out)
	roleID, userID, err := jobs.resolveScope(ctx, c, in.Scope)
	if err != nil {
		return nil, err
	}
	link := scripts.Job{Args: string(argsJSON), Output: string(outJSON)}
	if t.Builtin != nil {
		link.Builtin = t.Builtin.Name
	} else {
		link.ScriptID = &t.Script.ID
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	job, err := models.CreateScriptJobTx(ctx, tx, c.TenantID, c.UserID, in.Description, in.CronExpr, in.Timezone,
		in.ChannelID, in.RunOnce, in.RunAt, roleID, userID)
	if err != nil {
		return nil, err
	}
	link.JobID = job.ID
	if err := scripts.LinkJobTx(ctx, tx, c.TenantID, link); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("creating script job: %w", err)
	}
	return job, nil
}

// checkArgs validates a script's arguments and returns them as JSON.
func checkArgs(spec scripts.Spec, args map[string]any) ([]byte, error) {
	if args == nil {
		args = map[string]any{}
	}
	argsJSON, err := json.Marshal(args)
	if err != nil {
		return nil, argsErrf("args must be a JSON object")
	}
	if len(argsJSON) > scripts.MaxArgsBytes {
		return nil, argsErrf("args are %s; the most is %s", FormatBytes(int64(len(argsJSON))), FormatBytes(scripts.MaxArgsBytes))
	}
	if err := scripts.Validate(spec.InputSchema, argsJSON); err != nil {
		return nil, argsErrf("%s", err)
	}
	return argsJSON, nil
}

// Reschedule changes a script job's arguments or output routing. Only
// the job's owner may: the job runs with the owner's permissions, so
// anyone else choosing what it reads or where it sends would be using
// them. Others who manage the job can still rename or delete it.
func (s *ScriptService) Reschedule(ctx context.Context, c *Caller, job *models.Job, args map[string]any, output any) error {
	if !scriptPerson(c) || job.CreatedBy != c.UserID {
		return jobErrf("only the job's owner can change what a script job runs with or where its output goes")
	}
	link, err := s.store.GetJob(ctx, c.TenantID, job.ID)
	if err != nil {
		return err
	}
	var argsJSON, outJSON string
	if args != nil {
		t, err := s.resolve(ctx, c, linkRef(link))
		if err != nil {
			return err
		}
		r, err := s.runnableFor(ctx, t)
		if err != nil {
			return err
		}
		data, err := checkArgs(r.spec, args)
		if err != nil {
			return err
		}
		argsJSON = string(data)
	}
	if output != nil {
		out, err := parseScriptOutput(output)
		if err != nil {
			return err
		}
		if out.To == OutputSlack && out.ChannelID == "" && job.ChannelID == "" {
			return jobErrf("output to slack needs a channel: set channel_id")
		}
		data, _ := json.Marshal(out)
		outJSON = string(data)
	}
	return s.store.UpdateJob(ctx, c.TenantID, job.ID, argsJSON, outJSON)
}

func linkRef(link *scripts.Job) ScriptRef {
	if link.ScriptID != nil {
		return ScriptRef{ID: link.ScriptID.String()}
	}
	return ScriptRef{Name: link.Builtin, Scope: string(scripts.ScopeBuiltin)}
}

// ScheduledRun is one run of a script job: the run, and where its
// output goes.
type ScheduledRun struct {
	Run    *ScriptRun
	Output ScriptOutput
}

// ErrScriptRetired is returned by RunScheduled for a job whose script
// was retired or deleted: the job should stop, not retry.
var ErrScriptRetired = errors.New("the job's script is retired")

// RunScheduled runs the script a job is scheduled on, as the job's
// owner. Nothing is trusted from schedule time: the owner must still be
// able to see the script, it must still have an approved version (the
// one approved now, not the one approved then), and the stored
// arguments must still fit its schema.
func (s *ScriptService) RunScheduled(ctx context.Context, owner *Caller, jobID uuid.UUID) (*ScheduledRun, error) {
	link, err := s.store.GetJob(ctx, owner.TenantID, jobID)
	if err != nil {
		return nil, fmt.Errorf("loading what the job runs: %w", err)
	}
	if link.ScriptID == nil && link.Builtin == "" {
		return nil, ErrScriptRetired
	}
	var out ScriptOutput
	if err := json.Unmarshal([]byte(link.Output), &out); err != nil {
		return nil, fmt.Errorf("reading the job's output routing: %w", err)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(link.Args), &args); err != nil {
		return nil, fmt.Errorf("reading the job's arguments: %w", err)
	}
	if link.ScriptID != nil {
		sc, err := s.store.Get(ctx, owner.TenantID, *link.ScriptID)
		if errors.Is(err, scripts.ErrNotFound) || (err == nil && sc.Status == scripts.StatusRetired) {
			return nil, ErrScriptRetired
		}
	}
	run, err := s.Run(ctx, ScriptCall{Caller: owner, ScheduledJobID: &jobID}, linkRef(link), args)
	if err != nil {
		return nil, err
	}
	return &ScheduledRun{Run: run, Output: out}, nil
}

// JobOutcome records whether a script job's run failed and returns its
// consecutive-failure count before and after.
func (s *ScriptService) JobOutcome(ctx context.Context, tenantID, jobID uuid.UUID, failed bool) (before, after int, err error) {
	return s.store.RecordJobOutcome(ctx, tenantID, jobID, failed)
}

// PauseJob marks a script job inactive with a reason.
func (s *ScriptService) PauseJob(ctx context.Context, tenantID, jobID uuid.UUID, reason string) error {
	return s.store.PauseJob(ctx, tenantID, jobID, reason)
}

// PruneRuns trims a tenant's script run log.
func (s *ScriptService) PruneRuns(ctx context.Context, tenantID uuid.UUID, now time.Time) (int64, error) {
	return s.store.PruneRuns(ctx, tenantID, now)
}
