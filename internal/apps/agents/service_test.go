package agents

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

func TestParseModelRef(t *testing.T) {
	cases := []struct {
		in, wantRef, wantID string
		wantErr             bool
	}{
		{in: "anthropic:sonnet", wantRef: "anthropic:sonnet", wantID: anthropic.ModelSonnet()},
		{in: "anthropic:haiku", wantRef: "anthropic:haiku", wantID: anthropic.ModelHaiku()},
		{in: "anthropic:opus", wantRef: "anthropic:opus", wantID: anthropic.ModelOpus()},
		{in: " Anthropic:Sonnet ", wantRef: "anthropic:Sonnet", wantID: anthropic.ModelSonnet()},
		{in: "sonnet", wantRef: "anthropic:sonnet", wantID: anthropic.ModelSonnet()},
		{in: "anthropic:claude-custom-1", wantRef: "anthropic:claude-custom-1", wantID: "claude-custom-1"},
		{in: "openai:gpt-4", wantErr: true},
		{in: "anthropic:", wantErr: true},
		{in: "", wantErr: true},
	}
	for _, c := range cases {
		ref, err := ParseModelRef(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseModelRef(%q) = %v, want an error", c.in, ref)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseModelRef(%q): %v", c.in, err)
			continue
		}
		if ref.String() != c.wantRef || ref.ModelID() != c.wantID {
			t.Errorf("ParseModelRef(%q) = %q / %q, want %q / %q", c.in, ref.String(), ref.ModelID(), c.wantRef, c.wantID)
		}
	}
}

func TestCreate_DefaultsValidationAndUniqueName(t *testing.T) {
	w := newWorld(t)
	d, err := w.svc.Create(w.ctx, w.admin, CreateInput{Name: "  Promo Writer ", Description: "Writes promos."})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if d.Name != "Promo Writer" || d.DefaultModel != DefaultModelRef || !d.Enabled ||
		d.MaxTurnsPerRun != 20 || d.MaxRunsPerTask != 5 || d.DailyBudgetUSD != 5 {
		t.Errorf("unexpected defaults: %+v", d.Agent)
	}
	if len(d.Roles) != 0 || len(d.Granted) != 0 {
		t.Errorf("a new agent must start with no roles and no tools, got roles=%v tools=%v", d.Roles, d.Granted)
	}
	u, err := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, d.UserID)
	if err != nil || u == nil {
		t.Fatalf("agent user row: %v", err)
	}
	if !u.IsAgent || u.SlackUserID != models.AgentSlackID(d.UserID) || !models.IsAgentSlackID(u.SlackUserID) {
		t.Errorf("agent user should be marked is_agent with a synthetic slack id, got %+v", u)
	}
	if u.DisplayName == nil || *u.DisplayName != "Promo Writer" || u.Timezone == "" {
		t.Errorf("agent user needs a display name and timezone at creation so nothing asks Slack: %+v", u)
	}

	if _, err := w.svc.Create(w.ctx, w.admin, CreateInput{Name: "promo writer"}); !errors.Is(err, ErrNameTaken) {
		t.Errorf("duplicate name (case-insensitive): err = %v, want ErrNameTaken", err)
	}
	if _, err := w.svc.Create(w.ctx, w.admin, CreateInput{Name: "Other", Model: "openai:gpt-4"}); err == nil ||
		!strings.Contains(err.Error(), "unknown model provider") {
		t.Errorf("unknown provider must be refused at save, got %v", err)
	}
	if _, err := w.svc.Update(w.ctx, w.admin, "Promo Writer", UpdateInput{Model: ptr("mystery:model")}); err == nil {
		t.Error("unknown provider must be refused on update too")
	}
	if _, err := w.svc.Create(w.ctx, w.admin, CreateInput{Name: ""}); err == nil {
		t.Error("an agent needs a name")
	}
	if _, err := w.svc.Update(w.ctx, w.admin, "Promo Writer", UpdateInput{MaxTurnsPerRun: ptr(0)}); err == nil {
		t.Error("max_turns_per_run 0 must be refused")
	}
}

func TestDelete_IsSoftAndFreesTheName(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "list_tasks")
	tk := w.assign("Write something", a.UserID)
	if err := task.Service().AddComment(w.ctx, w.callerFor(a.UserID), tk.ID, "working on it"); err != nil {
		t.Fatalf("agent comment: %v", err)
	}

	if _, err := w.svc.Delete(w.ctx, w.admin, "Promo Writer"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := w.svc.Get(w.ctx, w.admin, "Promo Writer"); !errors.Is(err, ErrAgentNotFound) {
		t.Errorf("deleted agent by name: err = %v, want ErrAgentNotFound", err)
	}
	if _, err := w.svc.Get(w.ctx, w.admin, a.UserID.String()); !errors.Is(err, ErrAgentNotFound) {
		t.Errorf("deleted agent by id: err = %v, want ErrAgentNotFound", err)
	}
	if list, _ := w.svc.List(w.ctx, w.admin); len(list) != 0 {
		t.Errorf("deleted agent must leave the list, got %d", len(list))
	}
	gone, err := getAgent(w.ctx, w.pool, w.tenant.ID, a.UserID)
	if err != nil || gone == nil || gone.DeletedAt == nil || gone.Enabled {
		t.Fatalf("profile should remain, disabled and stamped deleted: %+v err=%v", gone, err)
	}
	if _, roles, _ := agentRoles(w.ctx, w.pool, w.tenant.ID, a.UserID); len(roles) != 0 {
		t.Errorf("deleted agent keeps roles %v", roles)
	}
	if granted, _ := listGrantedTools(w.ctx, w.pool, w.tenant.ID, a.UserID); len(granted) != 0 {
		t.Errorf("deleted agent keeps tools %v", granted)
	}
	// What it wrote keeps its author.
	if _, events := w.taskNow(tk.ID); !slices.Contains(commentsBy(events, a.UserID), "working on it") {
		t.Error("the deleted agent's comment should still be attributed to it")
	}
	// It can't be handed work any more.
	if _, err := task.Service().Create(w.ctx, w.maya, task.CreateInput{
		Title: "More", RoleName: roleMarketing, AssigneeUserID: &a.UserID,
	}); err == nil || !strings.Contains(err.Error(), "deleted") {
		t.Errorf("assigning to a deleted agent: err = %v, want a refusal", err)
	}
	// And the name is free again.
	if _, err := w.svc.Create(w.ctx, w.admin, CreateInput{Name: "Promo Writer"}); err != nil {
		t.Errorf("reusing a deleted agent's name: %v", err)
	}
}

func TestEffectiveToolsAndCompiledPolicy(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "list_tasks", "add_task_comment", "post_to_channel", "send_email")

	eff, err := w.svc.EffectiveTools(w.ctx, w.tenant.ID, a.UserID)
	if err != nil {
		t.Fatalf("EffectiveTools: %v", err)
	}
	want := []string{"list_tasks", "add_task_comment", "post_to_channel", "send_email",
		toolFinishTaskRun, "load_skill", "load_skill_file", "get_memory"}
	slices.Sort(want)
	if !slices.Equal(eff, want) {
		t.Errorf("EffectiveTools = %v\nwant grants + load_skill + load_skill_file + get_memory + finish_task_run = %v", eff, want)
	}

	p := compilePolicy(a.Granted, false)
	if p.AllowedTools == nil || !slices.Equal(*p.AllowedTools, want) {
		t.Errorf("AllowedTools = %v, want the effective tools %v", p.AllowedTools, want)
	}
	if !slices.Equal(p.ForceGate, []string{"post_to_channel", "send_email"}) {
		t.Errorf("ForceGate = %v, want exactly the granted external tools", p.ForceGate)
	}
	for _, name := range []string{"list_calendars", toolReplyInThread, "resolve_decision", "revise_decision_option", "update_decision"} {
		if slices.Contains(*p.AllowedTools, name) {
			t.Errorf("%s was not granted and must not be in the allowed tools", name)
		}
	}
	if !slices.Equal(a.NeedsApproval, p.ForceGate) {
		t.Errorf("get_agent should report the same approval set: %v", a.NeedsApproval)
	}

	threaded := compilePolicy(a.Granted, true)
	if !slices.Contains(*threaded.AllowedTools, toolReplyInThread) || threaded.ForcesGate(toolReplyInThread) {
		t.Error("a task with an origin thread allows reply_in_thread, ungated")
	}

	// No grants at all still compiles to a restriction, never to "anything".
	none := compilePolicy(nil, false)
	if none.AllowedTools == nil || !slices.Equal(*none.AllowedTools, []string{toolFinishTaskRun, "get_memory", "load_skill", "load_skill_file"}) {
		t.Errorf("an agent with no grants gets only finish_task_run, get_memory, load_skill and load_skill_file: %v", none.AllowedTools)
	}
}

// Classification has to agree with the gate: a tool that Kit gates by
// default leaves Kit, so calling it read or internal would let an agent's
// grant look approval-free when it is not; and every external tool must
// end up in ForceGate.
func TestCatalog_EffectsAgreeWithGatePolicies(t *testing.T) {
	w := newWorld(t)
	policies := tools.NewRegistry(w.ctx, w.admin, false).Policies()
	effects := toolEffects()
	if len(effects) < 20 {
		t.Fatalf("catalog has only %d classified tools; app tool metas are not being collected", len(effects))
	}
	for name, effect := range effects {
		if policies[name] == tools.PolicyGate && effect != services.EffectExternal {
			t.Errorf("%s is gated by default but classified %q; it must be external", name, effect)
		}
		gated := compilePolicy([]string{name}, false).ForcesGate(name)
		if gated != (effect == services.EffectExternal) {
			t.Errorf("%s (%s): ForceGate = %v", name, effect, gated)
		}
	}
	for _, name := range []string{"post_to_channel", "dm_user", "send_email", "web_fetch"} {
		if e, ok := ToolEffect(name); !ok || e != services.EffectExternal {
			t.Errorf("%s should be classified external, got %q (classified=%v)", name, e, ok)
		}
	}
}

func TestGrantTool_OnlyClassifiedTools(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")

	// Unclassified (real tools with no declared effect), never-grantable,
	// infrastructure, and made-up names are all refused.
	for _, tool := range []string{"create_job", "assign_role",
		toolReplyInThread, toolFinishTaskRun, "load_skill", "no_such_tool", ""} {
		if _, err := w.svc.GrantTool(w.ctx, w.admin, a.Name, tool); !errors.Is(err, ErrToolUnknown) {
			t.Errorf("granting %q: err = %v, want ErrToolUnknown", tool, err)
		}
	}
	if granted, _ := listGrantedTools(w.ctx, w.pool, w.tenant.ID, a.UserID); len(granted) != 0 {
		t.Fatalf("refused grants must write nothing, got %v", granted)
	}
	for _, g := range GrantableTools() {
		if _, ok := ToolEffect(g.Name); !ok || g.Effect == "" {
			t.Errorf("tool picker offers unclassified tool %q", g.Name)
		}
		if g.Name == toolReplyInThread || g.Name == toolFinishTaskRun || models.InfrastructureTools[g.Name] {
			t.Errorf("tool picker offers %q, which the run path owns", g.Name)
		}
	}
	// The refusal over MCP tells the admin what can be granted instead.
	out, isErr := w.mcp(w.admin, "grant_agent_tool", map[string]any{"agent": a.Name, "tool": "create_job"})
	if !isErr || !strings.Contains(out, "list_tasks") {
		t.Errorf("grant refusal should list grantable tools, got isErr=%v: %s", isErr, out)
	}

	// Granting twice is harmless; revoking removes it; revoking again says so.
	for range 2 {
		if _, err := w.svc.GrantTool(w.ctx, w.admin, a.Name, "list_tasks"); err != nil {
			t.Fatalf("grant: %v", err)
		}
	}
	d, err := w.svc.RevokeTool(w.ctx, w.admin, a.Name, "list_tasks")
	if err != nil || len(d.Granted) != 0 {
		t.Fatalf("revoke: granted=%v err=%v", d, err)
	}
	if _, err := w.svc.RevokeTool(w.ctx, w.admin, a.Name, "list_tasks"); err == nil {
		t.Error("revoking a tool it doesn't have should say so")
	}
}

func TestAdminOnly_NonAdminsAndAgentsRefused(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "list_tasks")
	run := &Run{ID: a.UserID, TenantID: w.tenant.ID, AgentUserID: a.UserID, Trigger: TriggerCode, Status: StatusCompleted}
	if err := insertRun(w.ctx, w.pool, run); err != nil {
		t.Fatalf("seeding run: %v", err)
	}
	agentCaller := w.callerFor(a.UserID)

	calls := map[string]map[string]any{
		"get_agent":         {"agent": a.Name},
		"create_agent":      {"name": "Sneaky", "description": "x"},
		"update_agent":      {"agent": a.Name, "description": "pwned"},
		"delete_agent":      {"agent": a.Name},
		"grant_agent_tool":  {"agent": a.Name, "tool": "post_to_channel"},
		"revoke_agent_tool": {"agent": a.Name, "tool": "list_tasks"},
		"set_agent_roles":   {"agent": a.Name, "roles": []any{"kitchen"}},
		toolScheduleAgent:   {"agent": a.Name, "cron_expr": "0 9 * * *", "instructions": "x"},
		toolUpdateSchedule:  {"schedule_id": uuid.NewString(), "paused": true},
		toolListSchedules:   {},
		toolAddBuiltin:      {"kind": "copywriter", "roles": []any{"kitchen"}},
		toolSignals:         {"agent": a.Name},
		toolConfigHistory:   {"agent": a.Name},
		toolRestoreConfig:   {"agent": a.Name, "version": float64(1)},
		toolAgentReview:     {"agent": a.Name},
	}
	// The two run-reading tools are not admin-only (a person may read a
	// run that was about them), but this run is about nobody: a member
	// can't open it and an agent can't use either tool at all.
	if out, isErr := w.mcp(w.maya, "get_agent_run", map[string]any{"run_id": run.ID.String()}); !isErr {
		t.Errorf("get_agent_run as a member on someone else's run: %s", out)
	}
	if out := w.mustMCP(w.maya, "list_agent_runs", map[string]any{}); !strings.Contains(out, "No agent runs") {
		t.Errorf("list_agent_runs as a member should be empty: %s", out)
	}
	for _, name := range []string{"list_agent_runs", "get_agent_run"} {
		if out, isErr := w.mcp(agentCaller, name, map[string]any{"run_id": run.ID.String()}); !isErr {
			t.Errorf("%s as an agent should be refused: %s", name, out)
		}
		if _, ok := tools.NewRegistry(w.ctx, agentCaller, true).Policies()[name]; ok {
			t.Errorf("agent registry offers %s", name)
		}
	}
	admin := 0
	for _, meta := range agentTools {
		if !meta.AdminOnly {
			continue
		}
		admin++
		args, ok := calls[meta.Name]
		if !ok {
			t.Errorf("admin tool %s has no refusal case in this test", meta.Name)
			continue
		}
		for who, c := range map[string]*services.Caller{"member": w.maya, "agent": agentCaller} {
			out, isErr := w.mcp(c, meta.Name, args)
			if !isErr || !strings.Contains(out, "Only admins") {
				t.Errorf("%s as %s over MCP: isErr=%v out=%q, want refusal", meta.Name, who, isErr, out)
			}
		}
	}
	if admin != len(calls) {
		t.Errorf("covered %d admin tools, registry has %d", len(calls), admin)
	}

	// Nothing changed.
	after, err := w.svc.Get(w.ctx, w.admin, a.Name)
	if err != nil {
		t.Fatalf("agent should still exist: %v", err)
	}
	if after.Description != a.Description || !slices.Equal(after.Granted, a.Granted) || !slices.Equal(after.Roles, a.Roles) {
		t.Errorf("refused calls changed the agent: before %+v after %+v", a, after)
	}
	if list, _ := w.svc.List(w.ctx, w.admin); len(list) != 1 {
		t.Errorf("refused create_agent made an agent: %d agents", len(list))
	}

	// On the agent-loop surface the management tools aren't even offered
	// to a non-admin, and finish_task_run only exists for an agent.
	for who, c := range map[string]*services.Caller{"member": w.maya, "agent": agentCaller} {
		defs := tools.NewRegistry(w.ctx, c, true).Policies()
		for name := range calls {
			if _, ok := defs[name]; ok {
				t.Errorf("%s registry offers admin tool %s", who, name)
			}
		}
		_, hasFinish := defs[toolFinishTaskRun]
		if hasFinish != c.AgentUser {
			t.Errorf("%s registry: finish_task_run offered = %v", who, hasFinish)
		}
	}
	adminDefs := tools.NewRegistry(w.ctx, w.admin, false).Policies()
	for name := range calls {
		if _, ok := adminDefs[name]; !ok {
			t.Errorf("admin registry is missing %s (agent/MCP parity)", name)
		}
	}
}

func TestAgentsCannotBeAdmin(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")

	if _, err := w.svc.SetRoles(w.ctx, w.admin, a.Name, []string{roleMarketing, models.RoleAdmin}); !errors.Is(err, services.ErrAgentAdmin) {
		t.Errorf("SetRoles with admin: err = %v, want ErrAgentAdmin", err)
	}
	// The general role tools refuse it too, not only the agents app.
	if err := services.NewRoleService(w.pool).Assign(w.ctx, w.admin, a.SlackUserID, models.RoleAdmin); !errors.Is(err, services.ErrAgentAdmin) {
		t.Errorf("RoleService.Assign admin to an agent: err = %v, want ErrAgentAdmin", err)
	}
	out, isErr := w.mcp(w.admin, "set_agent_roles", map[string]any{"agent": a.Name, "roles": []any{"admin"}})
	if !isErr || !strings.Contains(out, "can't be an admin") {
		t.Errorf("set_agent_roles admin over MCP: isErr=%v out=%q", isErr, out)
	}
	if _, roles, _ := agentRoles(w.ctx, w.pool, w.tenant.ID, a.UserID); !slices.Equal(roles, []string{roleMarketing}) {
		t.Errorf("roles after refused admin = %v, want unchanged", roles)
	}

	// Even if an admin row reached user_roles some other way, the caller
	// built for an agent is never an admin.
	if err := models.AssignRole(w.ctx, w.pool, w.tenant.ID, a.UserID, models.RoleAdmin); err != nil {
		t.Fatalf("forcing admin row: %v", err)
	}
	c := w.callerFor(a.UserID)
	if c.IsAdmin || !c.AgentUser {
		t.Errorf("agent caller: IsAdmin=%v AgentUser=%v, want false/true", c.IsAdmin, c.AgentUser)
	}
	if _, err := w.svc.List(w.ctx, c); !errors.Is(err, services.ErrForbidden) {
		t.Errorf("agent with a forced admin row managing agents: err = %v, want forbidden", err)
	}
}

func TestSetRoles_ReplacesAndIgnoresMember(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	d, err := w.svc.SetRoles(w.ctx, w.admin, a.Name, []string{"kitchen", models.RoleMember})
	if err != nil {
		t.Fatalf("SetRoles: %v", err)
	}
	if !slices.Equal(d.Roles, []string{"kitchen"}) {
		t.Errorf("roles = %v, want [kitchen] (replaced, member not stored)", d.Roles)
	}
	if _, err := w.svc.SetRoles(w.ctx, w.admin, a.Name, []string{"nope"}); !errors.Is(err, services.ErrRoleNotFound) {
		t.Errorf("unknown role: err = %v", err)
	}
	if d, _ := w.svc.SetRoles(w.ctx, w.admin, a.Name, nil); len(d.Roles) != 0 {
		t.Errorf("empty list should remove all roles, got %v", d.Roles)
	}
}

func TestTenantIsolation(t *testing.T) {
	a := newWorld(t)
	promo := a.agent("Promo Writer", "list_tasks")
	tk := a.assign("Tenant A task", promo.UserID)
	runA := a.onlyRun()

	// newWorld repoints the singletons at tenant B; the service is shared
	// and takes the tenant from each caller, which is what is under test.
	b := newWorld(t)

	for _, ref := range []string{promo.Name, promo.UserID.String()} {
		if _, err := b.svc.Get(b.ctx, b.admin, ref); !errors.Is(err, ErrAgentNotFound) {
			t.Errorf("tenant B reading tenant A's agent by %q: err = %v", ref, err)
		}
		if _, err := b.svc.Update(b.ctx, b.admin, ref, UpdateInput{Enabled: ptr(false)}); !errors.Is(err, ErrAgentNotFound) {
			t.Errorf("tenant B updating tenant A's agent: err = %v", err)
		}
		if _, err := b.svc.GrantTool(b.ctx, b.admin, ref, "post_to_channel"); !errors.Is(err, ErrAgentNotFound) {
			t.Errorf("tenant B granting to tenant A's agent: err = %v", err)
		}
		if _, err := b.svc.RevokeTool(b.ctx, b.admin, ref, "list_tasks"); !errors.Is(err, ErrAgentNotFound) {
			t.Errorf("tenant B revoking from tenant A's agent: err = %v", err)
		}
		if _, err := b.svc.SetRoles(b.ctx, b.admin, ref, nil); !errors.Is(err, ErrAgentNotFound) {
			t.Errorf("tenant B setting roles on tenant A's agent: err = %v", err)
		}
		if _, err := b.svc.Delete(b.ctx, b.admin, ref); !errors.Is(err, ErrAgentNotFound) {
			t.Errorf("tenant B deleting tenant A's agent: err = %v", err)
		}
	}
	if list, err := b.svc.List(b.ctx, b.admin); err != nil || len(list) != 0 {
		t.Errorf("tenant B lists %d agents (err %v), want 0", len(list), err)
	}
	if runs, err := b.svc.ListRuns(b.ctx, b.admin, "", 50); err != nil || len(runs) != 0 {
		t.Errorf("tenant B lists %d runs (err %v), want 0", len(runs), err)
	}
	if runs, err := b.svc.ListRuns(b.ctx, b.admin, promo.UserID.String(), 50); !errors.Is(err, ErrAgentNotFound) || len(runs) != 0 {
		t.Errorf("tenant B lists %d runs of tenant A's agent (err %v), want not found", len(runs), err)
	}
	if _, _, err := b.svc.GetRun(b.ctx, b.admin, runA.ID); !errors.Is(err, services.ErrNotFound) {
		t.Errorf("tenant B reading tenant A's run: err = %v", err)
	}
	if _, err := b.svc.FinishRun(b.ctx, b.admin, FinishInput{RunID: &runA.ID, Summary: "x", Outcome: OutcomeDone}); err == nil {
		t.Error("tenant B finishing tenant A's run must fail")
	}
	if _, err := b.svc.FinishRun(b.ctx, b.admin, FinishInput{JobID: runA.JobID, Summary: "x", Outcome: OutcomeDone}); err == nil {
		t.Error("tenant B finishing tenant A's run by job must fail")
	}
	if eff, _ := b.svc.EffectiveTools(b.ctx, b.tenant.ID, promo.UserID); slices.Contains(eff, "list_tasks") {
		t.Error("tenant A's grants leaked into tenant B's effective tools")
	}

	// The task's new columns are only reachable through its own tenant.
	if _, err := task.Service().GetUnscoped(b.ctx, b.tenant.ID, tk.ID); !errors.Is(err, services.ErrNotFound) {
		t.Errorf("tenant B reading tenant A's task: err = %v", err)
	}
	// A tenant A agent is not an agent in tenant B: no check, no run.
	isAgent, err := b.svc.checkAssign(b.ctx, b.admin, func() (role, user uuid.UUID, err error) { return b.admin.RoleIDs[0], uuid.Nil, nil }, promo.UserID)
	if isAgent || err != nil {
		t.Errorf("tenant B treating tenant A's agent as an agent: isAgent=%v err=%v", isAgent, err)
	}
	foreign := *tk
	foreign.TenantID = b.tenant.ID
	if res, err := b.svc.Enqueue(b.ctx, promo.UserID, &foreign, TriggerTask, nil); err != nil || res.Run != nil {
		t.Errorf("enqueueing tenant A's agent in tenant B: run=%v err=%v, want nothing", res.Run, err)
	}
	if n := len(b.runs()); n != 0 {
		t.Errorf("tenant B has %d runs, want 0", n)
	}
	// Expiry and prune in tenant B leave tenant A's rows alone.
	if _, err := b.pool.Exec(b.ctx, `UPDATE agent_runs SET status = 'waiting_decision', waiting_since = now() - interval '30 days' WHERE id = $1`, runA.ID); err != nil {
		t.Fatalf("backdating: %v", err)
	}
	if n, err := b.svc.ExpireWaitingRuns(b.ctx, b.tenant.ID, a.runs()[0].CreatedAt); err != nil || n != 0 {
		t.Errorf("tenant B expiry touched %d runs (err %v)", n, err)
	}
	if res, err := Prune(b.ctx, b.pool, b.tenant.ID, a.runs()[0].CreatedAt.AddDate(1, 0, 0), a.runs()[0].CreatedAt.AddDate(1, 0, 0)); err != nil || res.any() {
		t.Errorf("tenant B prune deleted tenant A rows: %+v err=%v", res, err)
	}
	if got := a.onlyRun(); got.Status != StatusWaitingDecision {
		t.Errorf("tenant A's run changed to %s", got.Status)
	}

	// Names are per tenant.
	if _, err := b.svc.Create(b.ctx, b.admin, CreateInput{Name: promo.Name}); err != nil {
		t.Errorf("tenant B reusing tenant A's agent name: %v", err)
	}
	// And tenant A's users.is_agent row is invisible to tenant B's lookups.
	if u, _ := models.GetUserByID(b.ctx, b.pool, b.tenant.ID, promo.UserID); u != nil {
		t.Error("tenant B can load tenant A's agent user")
	}
}
