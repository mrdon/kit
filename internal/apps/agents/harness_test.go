package agents

// Test harness: a real database, the real task and cards apps, the real
// scheduler and agent loop, and a scripted stand-in for the Anthropic API
// (an httptest server that replays canned Messages responses). No test in
// this package makes a live model or Slack call.

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
)

var initApps sync.Once

// scriptedLLM replays canned model responses in order and records what it
// was sent. When the script runs out it answers with a plain end_turn, so
// a run that makes an unexpected extra call ends rather than hanging.
type scriptedLLM struct {
	t        *testing.T
	mu       sync.Mutex
	steps    []anthropic.Response
	requests []anthropic.Request
	srv      *httptest.Server
	// onCall, when set, runs as model call n (counting from 1) arrives and
	// before it is answered: the place to make something happen "while
	// the run is working".
	onCall func(n int)
	// route, when set, answers a request by what it says rather than by
	// its place in the queue, which is what runs side by side need: their
	// calls arrive in no fixed order. It returns false to fall back to the
	// queue.
	route func(req anthropic.Request) (anthropic.Response, bool)
	// refuse, when set, can answer a request with an API error instead:
	// it returns the HTTP status (0 to answer normally) and the
	// retry-after header to send with it.
	refuse func(req anthropic.Request) (status int, retryAfter string)
}

func newScriptedLLM(t *testing.T) *scriptedLLM {
	t.Helper()
	l := &scriptedLLM{t: t}
	l.srv = httptest.NewServer(http.HandlerFunc(l.serve))
	t.Cleanup(l.srv.Close)
	return l
}

func (l *scriptedLLM) serve(w http.ResponseWriter, r *http.Request) {
	var req anthropic.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	l.mu.Lock()
	l.requests = append(l.requests, req)
	if hook, n := l.onCall, len(l.requests); hook != nil {
		l.mu.Unlock()
		hook(n)
		l.mu.Lock()
	}
	resp := anthropic.Response{
		Type: "message", Role: "assistant", StopReason: "end_turn",
		Content: []anthropic.Content{{Type: "text", Text: "(script exhausted)"}},
	}
	route, refuse := l.route, l.refuse
	l.mu.Unlock()
	if refuse != nil {
		if status, after := refuse(req); status != 0 {
			if after != "" {
				w.Header().Set("Retry-After", after)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
			return
		}
	}
	routed := false
	if route != nil {
		if r, ok := route(req); ok {
			resp, routed = r, true
		}
	}
	l.mu.Lock()
	if !routed && len(l.steps) > 0 {
		resp, l.steps = l.steps[0], l.steps[1:]
	}
	l.mu.Unlock()
	resp.ID = "msg_" + uuid.NewString()
	resp.Model = req.Model
	if resp.Usage == (anthropic.Usage{}) {
		resp.Usage = anthropic.Usage{InputTokens: 1000, OutputTokens: 100}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// script queues responses for the calls that follow.
func (l *scriptedLLM) script(steps ...anthropic.Response) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.steps = append(l.steps, steps...)
}

func (l *scriptedLLM) calls() []anthropic.Request {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]anthropic.Request(nil), l.requests...)
}

// callTool is a model response that calls one tool.
func callTool(name string, input map[string]any) anthropic.Response {
	return anthropic.Response{
		Type: "message", Role: "assistant", StopReason: "tool_use",
		Content: []anthropic.Content{{
			Type: "tool_use", ID: "toolu_" + uuid.NewString()[:8], Name: name, Input: input,
		}},
	}
}

// say is a model response that ends its turn with text.
func say(text string) anthropic.Response {
	return anthropic.Response{
		Type: "message", Role: "assistant", StopReason: "end_turn",
		Content: []anthropic.Content{{Type: "text", Text: text}},
	}
}

// world is one test's tenant with the full run path wired up.
type world struct {
	t      *testing.T
	ctx    context.Context
	pool   *pgxpool.Pool
	tenant *models.Tenant
	llm    *scriptedLLM
	slack  *kitslack.Client
	sched  *scheduler.Scheduler
	svc    *AgentService
	loop   *agent.Agent

	admin *services.Caller // a human admin
	maya  *services.Caller // a human in the marketing role
	omar  *services.Caller // a human in no role but member
}

const roleMarketing = "marketing"

// newWorld builds a tenant, three people, and points the package's app
// singletons at this test's scripted model and capturing Slack client.
// Tests using it share process-wide state and must not run in parallel.
//
// Its scheduler runs one agent job at a time, so a test that queues model
// responses in order gets them in order. newParallelWorld is the same
// world with the production lane limits.
func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWithLane(t, 1, 1)
}

// newParallelWorld is newWorld with the agent lane at its shipped limits:
// several runs at once, capped per tenant. Tests on it answer the model by
// content (scriptedLLM.route), not by order.
func newParallelWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWithLane(t, scheduler.DefaultAgentLaneMax, scheduler.DefaultAgentLanePerTenant)
}

func newWorldWithLane(t *testing.T, laneMax, perTenant int) *world {
	t.Helper()
	pool := testdb.Open(t)
	initApps.Do(func() { apps.Init(pool) })
	ctx := context.Background()

	teamID := "T_agents_" + uuid.NewString()
	tenant, err := models.UpsertTenant(ctx, pool, teamID, "agents-test", "encrypted-placeholder",
		models.SanitizeSlug("agents-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		t.Fatalf("creating tenant: %v", err)
	}
	t.Cleanup(func() { dropTenant(t, pool, tenant.ID) })

	w := &world{t: t, ctx: ctx, pool: pool, tenant: tenant, svc: instance.svc}
	for _, r := range []string{models.RoleAdmin, models.RoleMember, roleMarketing, "kitchen"} {
		if _, err := models.GetOrCreateRole(ctx, pool, tenant.ID, r, r); err != nil {
			t.Fatalf("creating role %s: %v", r, err)
		}
	}
	w.admin = w.person("Ada Admin", models.RoleAdmin)
	w.maya = w.person("Maya Marketing", roleMarketing)
	w.omar = w.person("Omar Outsider")

	w.llm = newScriptedLLM(t)
	w.slack = kitslack.NewDryRunClient("xoxb-test")
	loop := agent.NewAgent(pool, anthropic.NewClientAt("test-key", w.llm.srv.URL), nil, "")
	w.loop = loop
	// A scheduler copies the lane policy when it is built.
	scheduler.ConfigureAgentLane(laneMax, perTenant)
	w.sched = scheduler.New(pool, nil, loop)
	w.wireSingletons(loop)
	return w
}

// wireSingletons does what cmd/kit/main.go does at startup, with the
// test's model and Slack client in place of the real ones.
func (w *world) wireSingletons(loop *agent.Agent) {
	instance.agent = loop
	instance.svc.kicker = nil // tests drive the scheduler by hand
	instance.slackFor = func(context.Context, *models.Tenant) (*kitslack.Client, error) { return w.slack, nil }

	cardSvc := cards.ServiceForGating()
	// As cmd/kit does: the tools registered only for some callers (send_email)
	// are read from a registry of their own, and unknown names fail closed.
	reg := tools.NewRegistry(w.ctx, &services.Caller{TenantID: w.tenant.ID, IsAdmin: true}, false)
	policies, ownCard := reg.Policies(), reg.OwnCardTools()
	mail := email.SnapshotRegistry(w.ctx)
	maps.Copy(policies, mail.Policies())
	maps.Copy(ownCard, mail.OwnCardTools())
	cards.ConfigurePolicyLookup(func(name string) tools.Policy {
		if p, ok := policies[name]; ok {
			return p
		}
		return tools.PolicyGate
	})
	cards.ConfigureReviseHooks(map[string]cards.ReviseHook{"send_email": email.ReviseSend})
	cards.ConfigureOwnCardLookup(func(name string) bool { return ownCard[name] })
	cards.ConfigureToolExecutor(w.resolveExecutor)
	tools.SetGateCreator(cardSvc)
	w.t.Cleanup(func() { tools.SetGateCreator(nil) })
}

// resolveExecutor mirrors buildResolveToolExecutor in cmd/kit: an approved
// gated call runs as the approver through the normal registry path, with
// the Slack client under the persona of the agent whose run filed the card.
func (w *world) resolveExecutor(
	ctx context.Context, c *services.Caller, cardID, resolveToken uuid.UUID,
	toolName string, toolArguments json.RawMessage,
) (string, bool, error) {
	user, err := models.GetUserByID(ctx, w.pool, c.TenantID, c.UserID)
	if err != nil || user == nil {
		return "", false, err
	}
	approved := approval.WithToken(ctx, approval.Mint(cardID, resolveToken))
	reg := tools.NewRegistry(approved, c, false)
	slack := PersonaForCard(ctx, c.TenantID, cardID, w.slack)
	ec := &tools.ExecContext{Ctx: approved, Pool: w.pool, Slack: slack, Tenant: w.tenant, User: user}
	res, err := reg.ExecuteWithResult(ec, toolName, toolArguments)
	return res.Output, res.Halted, err
}

// person creates a human user holding the given roles and returns their
// caller, built the way every authenticated surface builds one.
func (w *world) person(name string, roles ...string) *services.Caller {
	w.t.Helper()
	u, err := models.GetOrCreateUser(w.ctx, w.pool, w.tenant.ID, "U"+strings.ToUpper(uuid.NewString()[:10]), name, "UTC")
	if err != nil {
		w.t.Fatalf("creating user %s: %v", name, err)
	}
	for _, r := range roles {
		if err := models.AssignRole(w.ctx, w.pool, w.tenant.ID, u.ID, r); err != nil {
			w.t.Fatalf("assigning %s to %s: %v", r, name, err)
		}
	}
	return w.callerFor(u.ID)
}

func (w *world) callerFor(userID uuid.UUID) *services.Caller {
	w.t.Helper()
	u, err := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, userID)
	if err != nil || u == nil {
		w.t.Fatalf("loading user %s: %v", userID, err)
	}
	cr, err := services.NewRoleService(w.pool).ResolveCallerRoles(w.ctx, w.tenant, u.ID)
	if err != nil {
		w.t.Fatalf("resolving roles: %v", err)
	}
	return services.NewUserCaller(w.tenant, u, cr)
}

// mcp calls one of the agents app's MCP tools as a caller and returns its
// text and whether the tool reported an error.
func (w *world) mcp(c *services.Caller, name string, args map[string]any) (string, bool) {
	w.t.Helper()
	for _, tool := range instance.RegisterMCPTools(w.pool, nil) {
		if tool.Tool.Name != name {
			continue
		}
		var req mcp.CallToolRequest
		req.Params.Name = name
		req.Params.Arguments = args
		res, err := tool.Handler(auth.WithCaller(w.ctx, c), req)
		if err != nil {
			w.t.Fatalf("mcp %s: %v", name, err)
		}
		var text strings.Builder
		for _, part := range res.Content {
			if tc, ok := part.(mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		return text.String(), res.IsError
	}
	w.t.Fatalf("no MCP tool named %s", name)
	return "", true
}

// mustMCP is mcp for a call the test expects to succeed.
func (w *world) mustMCP(c *services.Caller, name string, args map[string]any) string {
	w.t.Helper()
	out, isErr := w.mcp(c, name, args)
	if isErr {
		w.t.Fatalf("mcp %s failed: %s", name, out)
	}
	return out
}

// agent creates an enabled agent in the marketing role with the given
// tools, through the service, and returns its detail.
func (w *world) agent(name string, grants ...string) *AgentDetail {
	w.t.Helper()
	d, err := w.svc.Create(w.ctx, w.admin, CreateInput{Name: name, Description: "Write promo copy for events."})
	if err != nil {
		w.t.Fatalf("creating agent %s: %v", name, err)
	}
	if _, err := w.svc.SetRoles(w.ctx, w.admin, name, []string{roleMarketing}); err != nil {
		w.t.Fatalf("setting roles: %v", err)
	}
	for _, g := range grants {
		if _, err := w.svc.GrantTool(w.ctx, w.admin, name, g); err != nil {
			w.t.Fatalf("granting %s: %v", g, err)
		}
	}
	d, err = w.svc.Get(w.ctx, w.admin, d.UserID.String())
	if err != nil {
		w.t.Fatalf("reloading agent: %v", err)
	}
	return d
}

// assign creates a marketing task assigned to an agent, as Maya.
func (w *world) assign(title string, agentID uuid.UUID) *task.Task {
	w.t.Helper()
	t, err := task.Service().Create(w.ctx, w.maya, task.CreateInput{
		Title: title, RoleName: roleMarketing, AssigneeUserID: &agentID,
	})
	if err != nil {
		w.t.Fatalf("creating task: %v", err)
	}
	return t
}

// runDue lets the scheduler claim and run whatever is due for the tenant.
func (w *world) runDue() {
	w.t.Helper()
	w.sched.ProcessDueTasksForTenantForTest(w.ctx, w.tenant.ID)
}

// runs returns the tenant's runs, oldest first.
func (w *world) runs() []Run {
	w.t.Helper()
	rows, err := w.pool.Query(w.ctx,
		`SELECT `+runColumns+` FROM agent_runs WHERE tenant_id = $1 ORDER BY created_at, id`, w.tenant.ID)
	if err != nil {
		w.t.Fatalf("listing runs: %v", err)
	}
	out, err := collectRuns(rows)
	if err != nil {
		w.t.Fatalf("scanning runs: %v", err)
	}
	return out
}

// onlyRun returns the tenant's single run, failing if there isn't exactly one.
func (w *world) onlyRun() Run {
	w.t.Helper()
	runs := w.runs()
	if len(runs) != 1 {
		w.t.Fatalf("want exactly 1 run, got %d: %+v", len(runs), runs)
	}
	return runs[0]
}

// taskNow reloads a task with its activity log, oldest first.
func (w *world) taskNow(id uuid.UUID) (*task.Task, []task.TaskEvent) {
	w.t.Helper()
	t, err := task.Service().GetUnscoped(w.ctx, w.tenant.ID, id)
	if err != nil {
		w.t.Fatalf("reloading task: %v", err)
	}
	events, err := task.Service().History(w.ctx, w.admin, id, 100)
	if err != nil {
		w.t.Fatalf("loading history: %v", err)
	}
	return t, events
}

// comments returns the text of a task's comments by one author.
func commentsBy(events []task.TaskEvent, author uuid.UUID) []string {
	var out []string
	for _, e := range events {
		if e.EventType == "comment" && e.AuthorID != nil && *e.AuthorID == author {
			out = append(out, e.Content)
		}
	}
	return out
}

// pendingCards returns the tenant's pending decision cards.
func (w *world) pendingCards() []pendingCard {
	w.t.Helper()
	rows, err := w.pool.Query(w.ctx, `
		SELECT c.id, c.title, d.origin_job_id, d.origin_session_id,
			COALESCE((SELECT array_agg(r.name ORDER BY r.name)
				FROM app_card_scopes cs
				JOIN scopes s ON s.id = cs.scope_id AND s.tenant_id = cs.tenant_id
				JOIN roles r ON r.id = s.role_id AND r.tenant_id = s.tenant_id
				WHERE cs.tenant_id = c.tenant_id AND cs.card_id = c.id), '{}')
		FROM app_cards c
		JOIN app_card_decisions d ON d.card_id = c.id AND d.tenant_id = c.tenant_id
		WHERE c.tenant_id = $1 AND c.state = 'pending'
		ORDER BY c.created_at`, w.tenant.ID)
	if err != nil {
		w.t.Fatalf("listing cards: %v", err)
	}
	defer rows.Close()
	var out []pendingCard
	for rows.Next() {
		var c pendingCard
		if err := rows.Scan(&c.ID, &c.Title, &c.JobID, &c.SessionID, &c.Roles); err != nil {
			w.t.Fatalf("scanning card: %v", err)
		}
		out = append(out, c)
	}
	return out
}

type pendingCard struct {
	ID        uuid.UUID
	Title     string
	JobID     *uuid.UUID
	SessionID *uuid.UUID
	Roles     []string
}

// dropTenant removes a test tenant. Most tenant-scoped tables cascade from
// tenants; these older ones do not and have to go first.
func dropTenant(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	for _, table := range []string{"skill_references", "skill_scopes", "skills", "memories", "session_events", "sessions", "app_task_events", "app_tasks"} {
		if _, err := pool.Exec(ctx, "DELETE FROM "+table+" WHERE tenant_id = $1", tenantID); err != nil {
			t.Errorf("cleaning %s: %v", table, err)
		}
	}
	_, err := pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tenantID)
	// A tenant whose test wrote audit events (the events app does on every
	// publish) cannot be deleted: audit_events refuses DELETE by trigger,
	// by design. Such a tenant is left behind, as the events app's own
	// tests leave theirs.
	if err != nil && !strings.Contains(err.Error(), "audit_events is append-only") {
		t.Errorf("deleting test tenant: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }
