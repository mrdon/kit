package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

func registerJobTools(r *Registry, isAdmin bool) {
	for _, meta := range services.JobTools {
		if meta.AdminOnly && !isAdmin {
			continue
		}
		def := Def{
			Name:        meta.Name,
			Description: meta.Description,
			Schema:      meta.Schema,
			AdminOnly:   meta.AdminOnly,
			Handler:     jobHandler(meta.Name, r),
		}
		if meta.Name == "create_job" {
			def.GateCardPreview = createJobGatePreview
		}
		if meta.Name == "create_job" || meta.Name == "update_job" {
			def.GateHooks = scriptJobHooks(meta.Name)
		}
		r.Register(def)
	}
}

// createJobGatePreview customises the approval card when the agent sets
// require_approval on create_task. The description + schedule are what
// the user mostly wants to review; the card body preview component
// renders the full arguments.
func createJobGatePreview(_ *ExecContext, input json.RawMessage) GateCardPreview {
	var args struct {
		Description string `json:"description"`
	}
	_ = json.Unmarshal(input, &args)
	title := "Schedule job?"
	if args.Description != "" {
		title = "Schedule: " + truncateRunes(args.Description, 70)
	}
	return GateCardPreview{
		Title:        title,
		ApproveLabel: "Create job",
		SkipLabel:    "Don't create",
	}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func jobHandler(name string, r *Registry) HandlerFunc {
	switch name {
	case "create_job":
		return func(ec *ExecContext, input json.RawMessage) (string, error) {
			if out, handled, err := scriptJobCall(ec, name, input); handled || err != nil {
				return out, err
			}
			return handleCreateTask(ec, input, r)
		}
	case "list_jobs":
		return handleListTasks
	case "update_job":
		return func(ec *ExecContext, input json.RawMessage) (string, error) {
			if out, handled, err := scriptJobCall(ec, name, input); handled || err != nil {
				return out, err
			}
			return handleUpdateTask(ec, input, r)
		}
	default:
		return func(_ *ExecContext, _ json.RawMessage) (string, error) {
			return "", fmt.Errorf("unknown job tool: %s", name)
		}
	}
}

// parseAndValidatePolicy extracts the optional "policy" field from the
// tool input and validates it against the caller's registry. Returns
// (nil, "", nil) when no policy was supplied — the job gets today's
// behaviour. Returns (nil, userMessage, nil) on a user-correctable error
// (unknown key, unknown tool, wrong type). Only returns (nil, "", err)
// on internal failures.
func parseAndValidatePolicy(rawPolicy json.RawMessage, reg *Registry) (*models.Policy, string, error) {
	if len(rawPolicy) == 0 || string(rawPolicy) == "null" {
		return nil, "", nil
	}
	dec := json.NewDecoder(strings.NewReader(string(rawPolicy)))
	dec.DisallowUnknownFields()
	var p models.Policy
	if err := dec.Decode(&p); err != nil {
		return nil, "Invalid policy: " + err.Error(), nil
	}
	if p.AllowedTools != nil {
		for _, tname := range *p.AllowedTools {
			if !registryHasTool(reg, tname) && !models.InfrastructureTools[tname] {
				return nil, fmt.Sprintf("Policy allowed_tools: tool %q is not available to you.", tname), nil
			}
		}
	}
	for _, tname := range p.ForceGate {
		if !registryHasTool(reg, tname) && !models.InfrastructureTools[tname] {
			return nil, fmt.Sprintf("Policy force_gate: tool %q is not available to you.", tname), nil
		}
	}
	for tname, args := range p.PinnedArgs {
		if !registryHasTool(reg, tname) && !models.InfrastructureTools[tname] {
			return nil, fmt.Sprintf("Policy pinned_args: tool %q is not available to you.", tname), nil
		}
		for k, v := range args {
			switch v.(type) {
			case string, bool, float64, nil, []any, map[string]any:
				// OK — JSON-native types.
			default:
				return nil, fmt.Sprintf("Policy pinned_args[%s][%s]: unsupported value type %T.", tname, k, v), nil
			}
		}
	}
	return &p, "", nil
}

// registryHasTool reports whether the caller's registry includes a tool
// by that name. Used at create_task time so a non-admin can't stash an
// admin-only tool in allowed_tools / force_gate / pinned_args and have
// it silently fail at fire time.
func registryHasTool(reg *Registry, name string) bool {
	if reg == nil {
		return true // tests without a registry; defer to fire-time
	}
	_, ok := reg.defByName(name)
	return ok
}

func handleCreateTask(ec *ExecContext, input json.RawMessage, reg *Registry) (string, error) {
	var inp struct {
		Description string          `json:"description"`
		SkillName   string          `json:"skill_name"`
		CronExpr    string          `json:"cron_expr"`
		RunAt       string          `json:"run_at"`
		ChannelID   string          `json:"channel_id"`
		Scope       string          `json:"scope"`
		Policy      json.RawMessage `json:"policy"`
	}
	if err := json.Unmarshal(input, &inp); err != nil {
		return "", err
	}
	policy, msg, err := parseAndValidatePolicy(inp.Policy, reg)
	if err != nil {
		return "", err
	}
	if msg != "" {
		return msg, nil
	}

	if inp.ChannelID == "" {
		inp.ChannelID = ec.Channel
	}

	if inp.CronExpr == "" && inp.RunAt == "" {
		return "Provide either cron_expr (recurring) or run_at (one-time).", nil
	}
	if inp.CronExpr != "" && inp.RunAt != "" {
		return "Provide cron_expr or run_at, not both.", nil
	}

	tz := resolveTimezone(ec)
	runOnce := inp.RunAt != ""

	var runAt *time.Time
	if runOnce {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			return fmt.Sprintf("Invalid timezone %q.", tz), nil
		}
		t, err := time.ParseInLocation("2006-01-02T15:04:05", inp.RunAt, loc)
		if err != nil {
			t, err = time.ParseInLocation("2006-01-02T15:04", inp.RunAt, loc)
		}
		if err != nil {
			return "Invalid run_at format. Use ISO 8601: 2026-04-05T21:20:00", nil
		}
		if t.Before(time.Now()) {
			return "run_at must be in the future.", nil
		}
		runAt = &t
	}

	model := ClassifyTaskModel(ec.Ctx, ec.LLM, inp.Description)
	job, err := ec.Svc.Jobs.Create(ec.Ctx, ec.Caller(), services.CreateInput{
		Description: inp.Description,
		SkillName:   inp.SkillName,
		CronExpr:    inp.CronExpr,
		Timezone:    tz,
		ChannelID:   inp.ChannelID,
		Scope:       inp.Scope,
		Model:       model,
		RunOnce:     runOnce,
		RunAt:       runAt,
		Policy:      policy,
	})
	if errors.Is(err, services.ErrForbidden) {
		return "Only admins can create tenant-scoped jobs.", nil
	}
	if errors.Is(err, services.ErrNotFound) {
		return fmt.Sprintf("Skill %q not found.", inp.SkillName), nil
	}
	if err != nil {
		return "", err
	}

	label := "Next run"
	if runOnce {
		label = "Runs at"
	}
	return fmt.Sprintf("Job created (ID: %s, model: %s). %s: %s (%s)",
		job.ID, job.Model, label, job.NextRunAt.Format("Mon Jan 2 3:04 PM"), tz), nil
}

func resolveTimezone(ec *ExecContext) string {
	if ec.User.Timezone != "" {
		return ec.User.Timezone
	}
	info, err := ec.Slack.GetUserInfo(ec.Ctx, ec.User.SlackUserID)
	if err == nil && info.Timezone != "" {
		return info.Timezone
	}
	if ec.Tenant.Timezone != "" {
		return ec.Tenant.Timezone
	}
	return "UTC"
}

func handleListTasks(ec *ExecContext, input json.RawMessage) (string, error) {
	var args struct {
		IncludeSystem bool `json:"include_system"`
	}
	if len(input) > 0 {
		if err := json.Unmarshal(input, &args); err != nil {
			return "", fmt.Errorf("parsing list_jobs input: %w", err)
		}
	}
	caller := ec.Caller()
	jobs, err := ec.Svc.Jobs.List(ec.Ctx, caller, args.IncludeSystem)
	if err != nil {
		return "", err
	}
	return services.FormatJobList(jobs, caller.Location()), nil
}

func handleUpdateTask(ec *ExecContext, input json.RawMessage, reg *Registry) (string, error) {
	// SkillName uses a pointer so we can distinguish "not supplied"
	// (leave alone) from "empty string" (clear the skill_id).
	var inp struct {
		ID          string          `json:"id"`
		Description string          `json:"description"`
		SkillName   *string         `json:"skill_name"`
		Policy      json.RawMessage `json:"policy"`
		CronExpr    string          `json:"cron_expr"`
		Delete      bool            `json:"delete"`
	}
	if err := json.Unmarshal(input, &inp); err != nil {
		return "", err
	}
	jobID, err := uuid.Parse(inp.ID)
	if err != nil {
		return "Invalid job id.", nil
	}

	if inp.Delete {
		return deleteJob(ec, jobID)
	}

	policy, msg, err := parseAndValidatePolicy(inp.Policy, reg)
	if err != nil {
		return "", err
	}
	if msg != "" {
		return msg, nil
	}

	update := services.UpdateInput{SkillName: inp.SkillName, Policy: policy}
	if inp.Description != "" {
		update.Description = &inp.Description
	}
	if inp.CronExpr != "" {
		update.CronExpr = &inp.CronExpr
	}
	if update.Empty() {
		return services.JobUpdateNothing, nil
	}

	err = ec.Svc.Jobs.Update(ec.Ctx, ec.Caller(), jobID, update)
	if msg, refused := services.JobScheduleRefusal(err); refused {
		return msg, nil
	}
	if errors.Is(err, services.ErrNotFound) {
		if inp.SkillName != nil && *inp.SkillName != "" {
			return fmt.Sprintf("Job not found, or skill %q not found, or you don't have permission to update it.", *inp.SkillName), nil
		}
		return "Job not found or you don't have permission to update it.", nil
	}
	if err != nil {
		return "", err
	}
	return "Job updated.", nil
}

func deleteJob(ec *ExecContext, jobID uuid.UUID) (string, error) {
	err := ec.Svc.Jobs.Delete(ec.Ctx, ec.Caller(), jobID)
	if msg, refused := services.JobScheduleRefusal(err); refused {
		return msg, nil
	}
	if errors.Is(err, services.ErrNotFound) {
		return "Job not found or you don't have permission to delete it.", nil
	}
	if err != nil {
		return "", err
	}
	return "Job deleted.", nil
}
