package agents

// Handing work to an agent: the handoff tool on both surfaces, who may
// use which agent, what a non-admin's list_agents shows, and how a
// message is recognised as addressed to an agent by name.

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// kitchenAgent is an agent Maya has no role in common with.
func (w *world) kitchenAgent(name string) *AgentDetail {
	w.t.Helper()
	w.agent(name)
	d, err := w.svc.SetRoles(w.ctx, w.admin, name, []string{"kitchen"})
	if err != nil {
		w.t.Fatalf("moving %s to kitchen: %v", name, err)
	}
	return d
}

// tasksAssignedTo returns the titles of the tasks on an agent's desk.
func (w *world) tasksAssignedTo(a *AgentDetail) []string {
	w.t.Helper()
	rows, err := w.pool.Query(w.ctx,
		`SELECT title FROM app_tasks WHERE tenant_id = $1 AND assignee_user_id = $2 ORDER BY title`,
		w.tenant.ID, a.UserID)
	if err != nil {
		w.t.Fatalf("listing tasks: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			w.t.Fatalf("scanning: %v", err)
		}
		out = append(out, title)
	}
	return out
}

// loopTool runs one of the agents tools the way Kit's own loop would for
// a caller, and returns its output or its error text.
func (w *world) loopTool(c *services.Caller, name string, args map[string]any) (string, error) {
	w.t.Helper()
	input, err := json.Marshal(args)
	if err != nil {
		w.t.Fatalf("encoding args: %v", err)
	}
	reg := tools.NewRegistry(w.ctx, c, false)
	ec := &tools.ExecContext{Ctx: w.ctx, Pool: w.pool, Slack: w.slack, Tenant: w.tenant, User: w.userOf(c)}
	return reg.Execute(ec, name, input)
}

func TestHandoff_CreatesOneAssignedTaskPerDeliverable(t *testing.T) {
	w := newWorld(t)
	copywriter := w.agent("Copywriter")

	out := w.mustMCP(w.maya, toolHandoff, map[string]any{
		"agent": "copywriter", // names match whatever the case
		"tasks": []any{
			map[string]any{"title": "Post one", "description": "For trivia night."},
			map[string]any{"title": "Post two", "description": "A different angle."},
			map[string]any{"title": "Post three"},
		},
	})
	if got := w.tasksAssignedTo(copywriter); !slices.Equal(got, []string{"Post one", "Post three", "Post two"}) {
		t.Fatalf("tasks on the Copywriter's desk = %q, want one per deliverable", got)
	}
	runs := w.runs()
	if len(runs) != 3 {
		t.Fatalf("runs queued = %d, want 3: each task is its own run", len(runs))
	}
	for _, r := range runs {
		if r.Status != StatusQueued || r.RequestedBy == nil || *r.RequestedBy != w.maya.UserID {
			t.Errorf("run = %s requested by %v, want queued and requested by Maya", r.Status, r.RequestedBy)
		}
	}
	for _, want := range []string{"Handed 3 tasks to Copywriter in the marketing role", "Post one", "Post two", "Post three"} {
		if !strings.Contains(out, want) {
			t.Errorf("handoff reply missing %q: %s", want, out)
		}
	}
	if strings.Contains(out, "this thread") {
		t.Errorf("an MCP caller is not in a Slack thread: %s", out)
	}

	// The same call from Kit's own loop gives the same answer.
	loopOut, err := w.loopTool(w.maya, toolHandoff, map[string]any{
		"agent": "Copywriter", "tasks": []any{map[string]any{"title": "Post four"}},
	})
	if err != nil {
		t.Fatalf("handoff from Kit's loop: %v", err)
	}
	if !strings.Contains(loopOut, "Handed 1 task to Copywriter in the marketing role") {
		t.Errorf("loop handoff reply = %s", loopOut)
	}
}

func TestHandoff_RefusesWhatTheCallerCouldNotDoByHand(t *testing.T) {
	w := newWorld(t)
	copywriter := w.agent("Copywriter")
	w.kitchenAgent("Prep Planner")
	one := []any{map[string]any{"title": "Post"}}

	cases := []struct {
		name string
		who  *services.Caller
		args map[string]any
		want string
	}{
		{"no role in common", w.omar, map[string]any{"agent": "Copywriter", "tasks": one}, "no agents you can hand work to"},
		{"agent in another team", w.maya, map[string]any{"agent": "Prep Planner", "tasks": one}, "You can use: Copywriter"},
		{"agent that does not exist", w.maya, map[string]any{"agent": "Nobody", "tasks": one}, "no agent called"},
		{"an agent calling it", w.callerFor(copywriter.UserID), map[string]any{"agent": "Copywriter", "tasks": one}, "handoff is for people"},
		{"no tasks", w.maya, map[string]any{"agent": "Copywriter", "tasks": []any{}}, "one task per deliverable"},
		{"a task with no title", w.maya, map[string]any{"agent": "Copywriter", "tasks": []any{map[string]any{"description": "x"}}}, "needs a title"},
		{"a role the agent is not in", w.maya, map[string]any{"agent": "Copywriter", "tasks": one, "role_scope": "kitchen"}, "doesn't work in the kitchen role"},
	}
	for _, tc := range cases {
		out, isErr := w.mcp(tc.who, toolHandoff, tc.args)
		if !isErr || !strings.Contains(out, tc.want) {
			t.Errorf("%s: isErr=%v out=%q, want a refusal containing %q", tc.name, isErr, out, tc.want)
		}
	}
	many := make([]any, maxHandoffTasks+1)
	for i := range many {
		many[i] = map[string]any{"title": "Post"}
	}
	if out, isErr := w.mcp(w.maya, toolHandoff, map[string]any{"agent": "Copywriter", "tasks": many}); !isErr {
		t.Errorf("a handoff of %d tasks should be refused, got: %s", len(many), out)
	}
	if got := w.tasksAssignedTo(copywriter); len(got) != 0 {
		t.Errorf("refused handoffs created tasks: %q", got)
	}
	if n := len(w.runs()); n != 0 {
		t.Errorf("refused handoffs queued %d run(s)", n)
	}

	// An admin outside the agent's roles can still use it; the tasks land
	// in a role the agent works in.
	w.mustMCP(w.admin, toolHandoff, map[string]any{"agent": "Prep Planner", "tasks": one})
	var role string
	if err := w.pool.QueryRow(w.ctx, `
		SELECT r.name FROM app_tasks t
		JOIN scopes s ON s.id = t.scope_id AND s.tenant_id = t.tenant_id
		JOIN roles r ON r.id = s.role_id AND r.tenant_id = t.tenant_id
		WHERE t.tenant_id = $1 AND t.title = 'Post'`, w.tenant.ID).Scan(&role); err != nil {
		t.Fatalf("finding the admin's task: %v", err)
	}
	if role != "kitchen" {
		t.Errorf("admin handoff landed in %q, want the agent's role", role)
	}
}

// The handoff tool in Kit's loop names the agents the person may use and
// nobody else's, and is not there at all for someone with none.
func TestHandoff_LoopOffersItOnlyWithTheCallersOwnAgents(t *testing.T) {
	w := newWorld(t)
	copywriter := w.agent("Copywriter")
	w.kitchenAgent("Prep Planner")
	off := w.agent("Benched")
	if _, err := w.svc.Update(w.ctx, w.admin, off.Name, UpdateInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disabling: %v", err)
	}

	describe := func(c *services.Caller) (string, bool) {
		for _, d := range tools.NewRegistry(w.ctx, c, false).Definitions() {
			if d.Name == toolHandoff {
				return d.Description, true
			}
		}
		return "", false
	}
	maya, ok := describe(w.maya)
	if !ok {
		t.Fatal("Maya shares a role with the Copywriter and should be offered handoff")
	}
	if !strings.Contains(maya, "- Copywriter: Write promo copy for events.") {
		t.Errorf("Maya's handoff should list the Copywriter with its one line: %s", maya)
	}
	for _, hidden := range []string{"Prep Planner", "Benched"} {
		if strings.Contains(maya, hidden) {
			t.Errorf("Maya's handoff lists %s, which she cannot use", hidden)
		}
	}
	admin, ok := describe(w.admin)
	if !ok || !strings.Contains(admin, "Prep Planner") || !strings.Contains(admin, "Copywriter") || strings.Contains(admin, "Benched") {
		t.Errorf("an admin's handoff should list every enabled agent: %s", admin)
	}
	if _, ok := describe(w.omar); ok {
		t.Error("Omar has no agent to hand work to and should not be offered handoff")
	}
	if _, ok := describe(w.callerFor(copywriter.UserID)); ok {
		t.Error("an agent hands a task on with finish_task_run, not handoff")
	}
}

// list_agents for someone who is not an admin: the agents they can give
// work to, a name and a line each, and nothing an admin configured.
func TestListAgents_NonAdminSeesOnlyUsableAgentsByNameAndOneLine(t *testing.T) {
	w := newWorld(t)
	long := "Write promo copy for events.\nSECOND-LINE-OF-CHARTER: never mention prices. " + strings.Repeat("Detail. ", 40)
	if _, err := w.svc.Create(w.ctx, w.admin, CreateInput{Name: "Copywriter", Description: long, Model: "sonnet"}); err != nil {
		t.Fatalf("creating agent: %v", err)
	}
	if _, err := w.svc.SetRoles(w.ctx, w.admin, "Copywriter", []string{roleMarketing}); err != nil {
		t.Fatalf("roles: %v", err)
	}
	if _, err := w.svc.GrantTool(w.ctx, w.admin, "Copywriter", "post_to_channel"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	w.kitchenAgent("Prep Planner")

	out := w.mustMCP(w.maya, "list_agents", map[string]any{})
	if !strings.Contains(out, "- Copywriter: Write promo copy for events.") {
		t.Errorf("Maya's list should name the Copywriter and what it is for: %s", out)
	}
	for _, leak := range []string{"Prep Planner", "SECOND-LINE-OF-CHARTER", "post_to_channel", "sonnet", "marketing", "budget", "turns"} {
		if strings.Contains(out, leak) {
			t.Errorf("Maya's list leaks %q: %s", leak, out)
		}
	}
	if len(out) > 400 {
		t.Errorf("Maya's list is %d characters: a charter is being shown in full", len(out))
	}
	// Both surfaces say the same thing.
	if loop, err := w.loopTool(w.maya, "list_agents", map[string]any{}); err != nil || loop != out {
		t.Errorf("loop list_agents = %q (err %v), want the MCP text %q", loop, err, out)
	}

	if none := w.mustMCP(w.omar, "list_agents", map[string]any{}); !strings.Contains(none, "no agents you can hand work to") {
		t.Errorf("Omar's list = %s", none)
	}
	full := w.mustMCP(w.admin, "list_agents", map[string]any{})
	if !strings.Contains(full, "Prep Planner") || !strings.Contains(full, "Copywriter") {
		t.Errorf("an admin's list should have every agent: %s", full)
	}
	// get_agent stays admin-only: the roster is all a non-admin gets.
	if out, isErr := w.mcp(w.maya, "get_agent", map[string]any{"agent": "Copywriter"}); !isErr {
		t.Errorf("get_agent as a non-admin should be refused, got: %s", out)
	}
}

func TestAddressed_MatchesAnAgentsNameThenACommaOrColon(t *testing.T) {
	usable := []usableAgent{
		{Agent: Agent{Name: "Promo"}},
		{Agent: Agent{Name: "Promo Writer"}},
		{Agent: Agent{Name: "Copywriter"}},
	}
	cases := []struct{ text, agent, rest string }{
		{"Copywriter, two posts for Friday", "Copywriter", "two posts for Friday"},
		{"copywriter: two posts", "Copywriter", "two posts"},
		{"Promo Writer, a flyer", "Promo Writer", "a flyer"},
		{"Promo, a flyer", "Promo", "a flyer"},
		{"Copywriter please write two posts", "", ""},
		{"Copywriters, unite", "", ""},
		{"Copywriter,", "", ""},
		{"Hey Copywriter, two posts", "", ""},
		{"Nobody, two posts", "", ""},
	}
	for _, tc := range cases {
		a, rest := addressed(usable, tc.text)
		got := ""
		if a != nil {
			got = a.Name
		}
		if got != tc.agent || rest != tc.rest {
			t.Errorf("addressed(%q) = %q, %q; want %q, %q", tc.text, got, rest, tc.agent, tc.rest)
		}
	}
}

// A name only counts if the sender may use that agent, and the narrowed
// run can only hand to the agent that was named.
func TestDirect_OnlyForAnAgentTheSenderMayUse(t *testing.T) {
	w := newWorld(t)
	copywriter := w.agent("Copywriter")
	w.kitchenAgent("Prep Planner")
	router := NewRouter()
	input := func(c *services.Caller, text string) *agent.RunInput {
		return &agent.RunInput{Tenant: w.tenant, User: w.userOf(c), UserText: text, Model: "untouched"}
	}

	for name, in := range map[string]*agent.RunInput{
		"someone with no role in common": input(w.omar, "Copywriter, two posts"),
		"an agent in another team":       input(w.maya, "Prep Planner, a prep list"),
		"no name at the front":           input(w.maya, "two posts, please"),
	} {
		if _, ok := router.Direct(w.ctx, in); ok {
			t.Errorf("%s: treated as addressed to an agent", name)
		}
		if in.Model != "untouched" || len(in.OnlyTools) != 0 || in.SystemSuffix != "" {
			t.Errorf("%s: the run was changed anyway: %+v", name, in)
		}
	}

	in := input(w.maya, "<@U0KIT> Copywriter: two posts")
	ctx, ok := router.Direct(w.ctx, in)
	if !ok {
		t.Fatal("Maya naming the Copywriter should go straight to it")
	}
	if in.UserText != "two posts" || !slices.Equal(in.OnlyTools, directTools) || !slices.Equal(in.TerminalOnly, directTools) {
		t.Errorf("narrowed run = text %q, tools %v, terminal %v", in.UserText, in.OnlyTools, in.TerminalOnly)
	}
	// Under that context the handoff goes to the Copywriter or nowhere.
	admin := w.admin
	one := []HandoffTask{{Title: "A prep list"}}
	if _, err := w.svc.Handoff(ctx, admin, HandoffInput{Agent: "Prep Planner", Tasks: one}); err == nil ||
		!strings.Contains(err.Error(), "addressed to one agent by name") {
		t.Errorf("handing a named message to another agent: err = %v, want a refusal", err)
	}
	res, err := w.svc.Handoff(ctx, w.maya, HandoffInput{Agent: "Copywriter", Tasks: []HandoffTask{{Title: "Post"}}})
	if err != nil || len(res.Tasks) != 1 {
		t.Fatalf("handing it to the named agent: %v", err)
	}
	if got := res.Tasks[0]; got.AssigneeUserID == nil || *got.AssigneeUserID != copywriter.UserID {
		t.Error("the task should be the Copywriter's")
	}
}
