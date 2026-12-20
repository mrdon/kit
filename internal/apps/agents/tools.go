package agents

// One implementation of every tool, shared by the agent and MCP surfaces.
// Each surface (tools_agent.go, mcp.go) only turns its own input into the
// args map and wraps the text that comes back.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// toolArgs is a tool call's decoded JSON input.
type toolArgs map[string]any

func (a toolArgs) str(key string) string {
	s, _ := a[key].(string)
	return strings.TrimSpace(s)
}

func (a toolArgs) strPtr(key string) *string {
	s, ok := a[key].(string)
	if !ok {
		return nil
	}
	return &s
}

func (a toolArgs) boolean(key string) bool {
	b, _ := a[key].(bool)
	return b
}

func (a toolArgs) boolPtr(key string) *bool {
	b, ok := a[key].(bool)
	if !ok {
		return nil
	}
	return &b
}

// num reads a JSON number, which decodes as float64 on both surfaces.
func (a toolArgs) num(key string) *float64 {
	f, ok := a[key].(float64)
	if !ok {
		return nil
	}
	return &f
}

func (a toolArgs) intPtr(key string) *int {
	f := a.num(key)
	if f == nil {
		return nil
	}
	n := int(*f)
	return &n
}

func (a toolArgs) intOr(key string, def int) int {
	if n := a.intPtr(key); n != nil {
		return *n
	}
	return def
}

func (a toolArgs) strings(key string) ([]string, bool) {
	raw, ok := a[key].([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out, true
}

// callTool runs one agents tool for a caller and returns its text. jobID
// is the caller's own job when it is running inside the agent loop, which
// is how finish_task_run finds the run it is ending.
func (s *AgentService) callTool(ctx context.Context, c *services.Caller, name string, args toolArgs, jobID *uuid.UUID) (string, error) {
	if note := args.str("note"); note != "" {
		ctx = WithChangeNote(ctx, note)
	}
	switch name {
	case toolSignals, toolConfigHistory, toolRestoreConfig, toolAgentReview:
		return s.reviewTool(ctx, c, name, args)
	case "list_agents":
		return s.toolList(ctx, c)
	case "get_agent":
		return s.toolGet(ctx, c, args)
	case "create_agent":
		return s.toolCreate(ctx, c, args)
	case "update_agent":
		return s.toolUpdate(ctx, c, args)
	case "delete_agent":
		a, err := s.Delete(ctx, c, args.str("agent"))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Deleted agent %s. It no longer takes work; what it wrote is kept.", a.Name), nil
	case "grant_agent_tool":
		return s.toolGrant(ctx, c, args)
	case "revoke_agent_tool":
		d, err := s.RevokeTool(ctx, c, args.str("agent"), args.str("tool"))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Revoked %s from %s.", args.str("tool"), d.Name), nil
	case "set_agent_roles":
		return s.toolSetRoles(ctx, c, args)
	case "list_agent_runs":
		return s.toolListRuns(ctx, c, args)
	case "get_agent_run":
		return s.toolGetRun(ctx, c, args)
	case toolListTriggerKinds, toolCreateBinding, toolUpdateBinding, toolDeleteBinding, toolListBindings, toolSetOptin:
		return s.triggerTool(ctx, c, name, args)
	case toolHandoff:
		return s.toolHandoffCall(ctx, c, args)
	case toolFinishTaskRun:
		return s.toolFinish(ctx, c, args, jobID)
	}
	return "", fmt.Errorf("unknown agents tool: %s", name)
}

func (s *AgentService) toolList(ctx context.Context, c *services.Caller) (string, error) {
	if requireAdmin(c) != nil {
		// Not an admin: only who they may hand work to, and only a name
		// and a line about each.
		roster, err := s.Roster(ctx, c)
		if err != nil {
			return "", err
		}
		return services.FormatAgentRosterList(roster), nil
	}
	agents, err := s.List(ctx, c)
	if err != nil {
		return "", err
	}
	views := make([]services.AgentView, 0, len(agents))
	for i := range agents {
		views = append(views, agentView(&agents[i]))
	}
	return services.FormatAgentList(views), nil
}

func (s *AgentService) toolGet(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	d, err := s.Get(ctx, c, args.str("agent"))
	if err != nil {
		return "", err
	}
	out := services.FormatAgentDetail(agentView(d))
	if bs, err := s.ListBindings(ctx, c, "", d.UserID.String()); err == nil && len(bs) > 0 {
		out += "\n\nTriggers:\n" + formatBindings(bs)
	}
	if args.boolean("show_grantable") {
		out += "\n\nTools that can be granted:\n" + grantableText()
	}
	return out, nil
}

func (s *AgentService) toolCreate(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	d, err := s.Create(ctx, c, CreateInput{
		Name:           args.str("name"),
		Description:    args.str("description"),
		Model:          args.str("model"),
		IconEmoji:      args.str("icon_emoji"),
		HomeChannel:    args.str("home_channel"),
		MaxTurnsPerRun: args.intOr("max_turns_per_run", 0),
		MaxRunsPerTask: args.intOr("max_runs_per_task", 0),
		DailyBudgetUSD: args.num("daily_budget_usd"),
	})
	if err != nil {
		return "", err
	}
	return "Created agent.\n\n" + services.FormatAgentDetail(agentView(d)), nil
}

func (s *AgentService) toolUpdate(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	d, err := s.Update(ctx, c, args.str("agent"), UpdateInput{
		Name:           args.strPtr("name"),
		Description:    args.strPtr("description"),
		Model:          args.strPtr("model"),
		IconEmoji:      args.strPtr("icon_emoji"),
		HomeChannel:    args.strPtr("home_channel"),
		Enabled:        args.boolPtr("enabled"),
		MaxTurnsPerRun: args.intPtr("max_turns_per_run"),
		MaxRunsPerTask: args.intPtr("max_runs_per_task"),
		DailyBudgetUSD: args.num("daily_budget_usd"),
	})
	if err != nil {
		return "", err
	}
	return "Updated agent.\n\n" + services.FormatAgentDetail(agentView(d)), nil
}

func (s *AgentService) toolGrant(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	tool := args.str("tool")
	d, err := s.GrantTool(ctx, c, args.str("agent"), tool)
	if errors.Is(err, ErrToolUnknown) {
		return "", fmt.Errorf("%w. Tools that can be granted:\n%s", err, grantableText())
	}
	if err != nil {
		return "", err
	}
	effect, _ := ToolEffect(tool)
	note := "It runs without asking."
	if grantRevealsData(tool) {
		note += " It shows admin-only data, and what the agent writes about it (summary, comments, replies, files in role folders) is visible to the roles the agent works in. " +
			"Kit therefore lets the agent use it only on tasks an admin assigned, never on tasks about one person."
	}
	if effect == services.EffectExternal {
		note = "It leaves Kit, so every call files an approval card for the task's team."
	}
	return fmt.Sprintf("Granted %s to %s. %s", tool, d.Name, note), nil
}

func (s *AgentService) toolSetRoles(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	roles, ok := args.strings("roles")
	if !ok {
		return "", errors.New("roles is required: a list of role names (empty to remove all)")
	}
	d, err := s.SetRoles(ctx, c, args.str("agent"), roles)
	if err != nil {
		return "", err
	}
	if len(d.Roles) == 0 {
		return d.Name + " now has no roles beyond member.", nil
	}
	return fmt.Sprintf("%s now works in: %s.", d.Name, strings.Join(d.Roles, ", ")), nil
}

func (s *AgentService) toolListRuns(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	taskID, err := parseTaskID(args.str("task_id"))
	if err != nil {
		return "", err
	}
	runs, err := s.ListRunsFiltered(ctx, c, RunFilter{Agent: args.str("agent"), TaskID: taskID, Limit: args.intOr("limit", 20)})
	if err != nil {
		return "", err
	}
	names := map[uuid.UUID]string{}
	views := make([]services.AgentRunView, 0, len(runs))
	for i := range runs {
		views = append(views, s.runView(ctx, &runs[i], names))
	}
	return services.FormatAgentRunList(views), nil
}

func (s *AgentService) toolGetRun(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	id, err := uuid.Parse(args.str("run_id"))
	if err != nil {
		return "", errors.New("run_id must be a UUID (see list_agent_runs)")
	}
	run, events, err := s.GetRun(ctx, c, id)
	if err != nil {
		return "", err
	}
	view := s.runView(ctx, run, map[uuid.UUID]string{})
	transcript := services.FormatSessionEvents(events)
	if !mayReadTranscript(c, run) {
		transcript = "(withheld: this run was about " + view.Subject + ", and it read their own data. Only they can open its transcript.)"
	}
	return services.FormatAgentRunDetail(view, transcript) + s.sandboxNote(ctx, run), nil
}

func (s *AgentService) toolFinish(ctx context.Context, c *services.Caller, args toolArgs, jobID *uuid.UUID) (string, error) {
	in := FinishInput{
		JobID:        jobID,
		Summary:      args.str("summary"),
		Outcome:      args.str("outcome"),
		NextAssignee: args.str("next_assignee"),
		Files:        fileNotes(args),
	}
	if ref := args.str("run_id"); ref != "" {
		id, err := uuid.Parse(ref)
		if err != nil {
			return "", errors.New("run_id must be a UUID")
		}
		in.RunID, in.JobID = &id, nil
	}
	res, err := s.FinishRun(ctx, c, in)
	if err != nil {
		return "", err
	}
	return formatFinish(res), nil
}

func formatFinish(res *FinishResult) string {
	if res.TaskProblem != "" {
		return "Run finished, but the task could not be updated as asked and was blocked instead: " + res.TaskProblem
	}
	if res.Run == nil || res.Run.TaskID == nil {
		return "Run finished. Summary saved on the run."
	}
	switch res.Outcome {
	case OutcomeDone:
		return "Run finished. Summary added and the task closed."
	case OutcomeBlocked:
		return "Run finished. Summary added and the task blocked for a person."
	default:
		who := res.Assignee
		if who == "" {
			who = "the next assignee"
		}
		return "Run finished. Summary added and the task handed to " + who + "."
	}
}

func agentView(d *AgentDetail) services.AgentView {
	return services.AgentView{
		ID: d.UserID.String(), Name: d.Name, Description: d.Description,
		Model: d.DefaultModel, IconEmoji: d.IconEmoji, HomeChannel: d.HomeChannel, Enabled: d.Enabled,
		MaxTurnsPerRun: d.MaxTurnsPerRun, MaxRunsPerTask: d.MaxRunsPerTask,
		DailyBudgetUSD: d.DailyBudgetUSD, Roles: d.Roles, Tools: d.Granted,
		NeedsApproval: d.NeedsApproval,
	}
}

func (s *AgentService) runView(ctx context.Context, r *Run, names map[uuid.UUID]string) services.AgentRunView {
	name, ok := names[r.AgentUserID]
	if !ok {
		name = r.AgentUserID.String()
		if a, err := getAgent(ctx, s.pool, r.TenantID, r.AgentUserID); err == nil && a != nil {
			name = a.Name
		}
		names[r.AgentUserID] = name
	}
	v := services.AgentRunView{
		ID: r.ID.String(), AgentName: name, Trigger: r.Trigger, Status: r.Status,
		Model: r.Model, CostUSD: r.CostUSD, TokensIn: r.InputTokens, TokensOut: r.OutputTokens,
		TokensCacheRead: r.CacheReadTokens, TokensCacheWrite: r.CacheWriteTokens,
		Summary: r.Summary, Error: r.Error, CreatedAt: r.CreatedAt, Finished: r.FinishedAt,
	}
	if r.TaskID != nil {
		v.TaskID = r.TaskID.String()
	}
	if r.OnBehalfOf != nil {
		v.SummaryWithheld = r.Summary == "" && r.Status != StatusQueued && r.Status != StatusRunning
		v.Subject = "(someone)"
		if u, err := models.GetUserByID(ctx, s.pool, r.TenantID, *r.OnBehalfOf); err == nil && u != nil && u.DisplayName != nil {
			v.Subject = *u.DisplayName
		}
	}
	return v
}

func grantableText() string {
	byEffect := map[services.ToolEffect][]string{}
	for _, t := range GrantableTools() {
		byEffect[t.Effect] = append(byEffect[t.Effect], t.Name)
	}
	return services.FormatGrantableTools(byEffect)
}

// toolError turns a service error into the text a tool returns. Both
// surfaces use it so a refusal reads the same on each.
func toolError(err error) string {
	switch {
	case errors.Is(err, services.ErrForbidden):
		return "Only admins can manage agents."
	case errors.Is(err, ErrBindingForbidden):
		return ErrBindingForbidden.Error() + "."
	case errors.Is(err, ErrBindingNotFound):
		return ErrBindingNotFound.Error()
	case errors.Is(err, ErrAgentNotFound):
		return "No such agent. list_agents shows the ones there are."
	case errors.Is(err, services.ErrNotFound):
		return "Not found."
	}
	return err.Error()
}
