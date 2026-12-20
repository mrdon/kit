package agents

// Test harness for library scripts (R4): a world with the script
// sandbox, the run host and the scheduled-script runner wired the way
// cmd/kit/main.go wires them, and helpers that drive the tools the way
// a person does.

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
	"github.com/mrdon/kit/internal/scripts/scriptjobs"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/tools"
)

// alertLog records what the scheduled-script runner tells job owners.
type alertLog struct {
	mu    sync.Mutex
	texts []string
}

func (a *alertLog) NotifyJobOwner(_ context.Context, _ models.Job, text string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.texts = append(a.texts, text)
	return nil
}

func (a *alertLog) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.texts...)
}

type scriptWorld struct {
	*world
	sut    SandboxUnderTest
	alerts *alertLog
	all    *services.Services
	// base is how many sessions the sandbox had opened before the test
	// did anything (a real runner is probed once when it starts).
	base int
}

// newScriptWorld is newWorld plus library scripts on the given sandbox.
// A nil factory leaves no sandbox configured at all.
func newScriptWorld(t *testing.T, f SandboxFactory) *scriptWorld {
	t.Helper()
	w := newWorld(t)
	sw := &scriptWorld{world: w, alerts: &alertLog{}, all: services.New(w.pool, nil, "", nil)}
	if f != nil {
		sw.sut = w.start(f)
		services.SetScriptSandbox(ScriptSandbox(sw.sut.Sandbox))
		sw.base = sw.sut.Opened()
	}
	services.SetScriptRunHost(ScriptRunHost())
	scriptjobs.Register(scriptjobs.Deps{
		Pool: w.pool, Svc: sw.all, Cards: cards.ServiceForGating(), Alerter: sw.alerts,
		SlackFor: func(context.Context, *models.Tenant) (*kitslack.Client, error) { return w.slack, nil },
	})
	t.Cleanup(func() {
		services.SetScriptSandbox(nil)
		services.SetScriptRunHost(nil)
		scheduler.ClearJobRunnerForTest(string(models.JobTypeScript))
	})
	return sw
}

// opened is how many sandbox sessions the test has opened; 0 with no
// sandbox.
func (sw *scriptWorld) opened() int {
	if sw.sut.Opened == nil {
		return 0
	}
	return sw.sut.Opened() - sw.base
}

func (sw *scriptWorld) live() int {
	if sw.sut.Live == nil {
		return 0
	}
	return sw.sut.Live()
}

// tool calls a tool on the agent surface as a person, through the
// registry, exactly as chat does: no approval token on the context.
func (sw *scriptWorld) tool(c *services.Caller, name string, args map[string]any) tools.ExecResult {
	sw.t.Helper()
	user, err := models.GetUserByID(sw.ctx, sw.pool, c.TenantID, c.UserID)
	if err != nil || user == nil {
		sw.t.Fatalf("loading user: %v", err)
	}
	input, _ := json.Marshal(args)
	ec := &tools.ExecContext{Ctx: sw.ctx, Pool: sw.pool, Slack: sw.slack, Tenant: sw.tenant, User: user, Svc: sw.all}
	res, err := tools.NewRegistry(sw.ctx, c, false).ExecuteWithResult(ec, name, input)
	if err != nil {
		return tools.ExecResult{Output: "ERROR: " + err.Error()}
	}
	return res
}

// must is tool for a call whose output must contain want.
func (sw *scriptWorld) must(c *services.Caller, name string, args map[string]any, want string) string {
	sw.t.Helper()
	out := sw.tool(c, name, args).Output
	if !strings.Contains(out, want) {
		sw.t.Fatalf("%s = %q, want it to contain %q", name, out, want)
	}
	return out
}

var uuidRe = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

func firstUUID(t *testing.T, text string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(uuidRe.FindString(text))
	if err != nil {
		t.Fatalf("no id in %q", text)
	}
	return id
}

// echoSource prints a greeting from its arguments.
const echoSource = `import json, os
args = json.load(open(os.path.join(os.environ["KIT_IN"], "args.json")))
print("hello " + args.get("who", "world"))
`

var echoSchema = map[string]any{"type": "object", "properties": map[string]any{"who": map[string]any{"type": "string", "maxLength": 40}}}

// save saves a draft of a script that prints a greeting, and returns the
// script's id.
func (sw *scriptWorld) save(c *services.Caller, name, scope, source string) uuid.UUID {
	sw.t.Helper()
	out := sw.must(c, "save_script", map[string]any{
		"name": name, "scope": scope, "description": "Says hello", "source": source, "input_schema": echoSchema,
	}, "Saved draft version")
	return firstUUID(sw.t, out)
}

// requestApproval calls approve_script as a person and returns the card
// Kit filed for it.
func (sw *scriptWorld) requestApproval(requester *services.Caller, scriptID uuid.UUID, version int) uuid.UUID {
	sw.t.Helper()
	var res tools.ExecResult
	card := sw.newCard(func() {
		res = sw.tool(requester, "approve_script", map[string]any{"script_id": scriptID.String(), "version": version})
	})
	if !res.Halted || card == uuid.Nil {
		sw.t.Fatalf("approve_script did not file a card: %q", res.Output)
	}
	return card
}

// approve gets a draft approved: requester asks, approver answers.
func (sw *scriptWorld) approve(requester, approver *services.Caller, scriptID uuid.UUID, version int) {
	sw.t.Helper()
	cardID := sw.requestApproval(requester, scriptID, version)
	if _, err := cards.ServiceForGating().ResolveDecision(sw.ctx, approver, cardID, "approve", noDM{}); err != nil {
		sw.t.Fatalf("approving version %d: %v", version, err)
	}
	if st := sw.scriptStatus(scriptID); st != "approved" {
		sw.t.Fatalf("after approval the script is %s", st)
	}
}

// approved saves and approves an echo script as admin in one step.
func (sw *scriptWorld) approved(name, scope, source string) uuid.UUID {
	sw.t.Helper()
	id := sw.save(sw.admin, name, scope, source)
	sw.approve(sw.admin, sw.admin, id, 1)
	return id
}

func (sw *scriptWorld) scriptStatus(id uuid.UUID) string {
	sw.t.Helper()
	var st string
	if err := sw.pool.QueryRow(sw.ctx, `SELECT status FROM scripts WHERE tenant_id = $1 AND id = $2`, sw.tenant.ID, id).Scan(&st); err != nil {
		sw.t.Fatalf("reading script: %v", err)
	}
	return st
}

func (sw *scriptWorld) cardBody(id uuid.UUID) string {
	sw.t.Helper()
	var body string
	if err := sw.pool.QueryRow(sw.ctx, `SELECT body FROM app_cards WHERE tenant_id = $1 AND id = $2`, sw.tenant.ID, id).Scan(&body); err != nil {
		sw.t.Fatalf("reading card: %v", err)
	}
	return body
}

// newCard runs fn and returns the one card it filed, or uuid.Nil.
func (sw *scriptWorld) newCard(fn func()) uuid.UUID {
	sw.t.Helper()
	before := map[uuid.UUID]bool{}
	for _, c := range sw.pendingCards() {
		before[c.ID] = true
	}
	fn()
	for _, c := range sw.pendingCards() {
		if !before[c.ID] {
			return c.ID
		}
	}
	return uuid.Nil
}

// ask calls create_job or update_job for a script job as a person and
// returns the confirmation card Kit filed. Nothing has happened yet.
func (sw *scriptWorld) ask(c *services.Caller, tool string, args map[string]any) uuid.UUID {
	sw.t.Helper()
	var res tools.ExecResult
	card := sw.newCard(func() { res = sw.tool(c, tool, args) })
	if !res.Halted || card == uuid.Nil {
		sw.t.Fatalf("%s did not file a confirmation card: %q", tool, res.Output)
	}
	return card
}

// confirmed is ask, then the same person confirming the card.
func (sw *scriptWorld) confirmed(c *services.Caller, tool string, args map[string]any) {
	sw.t.Helper()
	card := sw.ask(c, tool, args)
	if _, err := cards.ServiceForGating().ResolveDecision(sw.ctx, c, card, "approve", noDM{}); err != nil {
		sw.t.Fatalf("confirming %s: %v", tool, err)
	}
}

// schedule creates a script job as a person, who confirms the card, and
// returns the job's id.
func (sw *scriptWorld) schedule(c *services.Caller, scriptID uuid.UUID, args, output map[string]any) uuid.UUID {
	sw.t.Helper()
	sw.confirmed(c, "create_job", map[string]any{
		"description": "Nightly script", "cron_expr": "0 3 * * *",
		"script_id": scriptID.String(), "script_args": args, "output": output,
	})
	var id uuid.UUID
	if err := sw.pool.QueryRow(sw.ctx, `
		SELECT id FROM jobs WHERE tenant_id = $1 AND job_type = 'script' AND created_by = $2
		ORDER BY created_at DESC, id LIMIT 1`, sw.tenant.ID, c.UserID).Scan(&id); err != nil {
		sw.t.Fatalf("the confirmed card created no job: %v", err)
	}
	return id
}

// channel sets a Slack channel up in Kit for a role, the way
// configure_slack_channel does.
func (sw *scriptWorld) channel(slackID, role string) {
	sw.t.Helper()
	r, err := models.GetOrCreateRole(sw.ctx, sw.pool, sw.tenant.ID, role, role)
	if err != nil {
		sw.t.Fatalf("finding role %s: %v", role, err)
	}
	scope, err := models.GetOrCreateScope(sw.ctx, sw.pool, sw.tenant.ID, &r.ID, nil)
	if err != nil {
		sw.t.Fatalf("making scope: %v", err)
	}
	var id uuid.UUID
	if err := sw.pool.QueryRow(sw.ctx, `
		INSERT INTO app_slack_channels (tenant_id, slack_channel_id, channel_name) VALUES ($1, $2, $2) RETURNING id`,
		sw.tenant.ID, slackID).Scan(&id); err != nil {
		sw.t.Fatalf("setting up channel: %v", err)
	}
	sw.exec(`INSERT INTO app_slack_channel_scopes (tenant_id, channel_id, scope_id) VALUES ($1, $2, $3)`, sw.tenant.ID, id, scope)
}

// fire makes a job due and lets the scheduler run it.
func (sw *scriptWorld) fire(jobID uuid.UUID) {
	sw.t.Helper()
	if _, err := sw.pool.Exec(sw.ctx, `
		UPDATE jobs SET next_run_at = now() - interval '1 minute' WHERE tenant_id = $1 AND id = $2 AND status = 'active'`,
		sw.tenant.ID, jobID); err != nil {
		sw.t.Fatalf("making job due: %v", err)
	}
	sw.runDue()
}

type jobState struct {
	Status    string
	LastError string
	Failures  int
	Due       bool
}

func (sw *scriptWorld) job(jobID uuid.UUID) jobState {
	sw.t.Helper()
	var st jobState
	err := sw.pool.QueryRow(sw.ctx, `
		SELECT j.status, COALESCE(j.last_error, ''), sj.consecutive_failures, j.next_run_at <= now()
		FROM jobs j JOIN script_jobs sj ON sj.tenant_id = j.tenant_id AND sj.job_id = j.id
		WHERE j.tenant_id = $1 AND j.id = $2`, sw.tenant.ID, jobID).Scan(&st.Status, &st.LastError, &st.Failures, &st.Due)
	if err != nil {
		sw.t.Fatalf("reading job: %v", err)
	}
	return st
}

type runRow struct {
	Trigger, Status, Args, Summary, Error string
	InAgentRun                            bool
}

// scriptRuns returns the tenant's script runs, oldest first.
func (sw *scriptWorld) scriptRuns() []runRow {
	sw.t.Helper()
	rows, err := sw.pool.Query(sw.ctx, `
		SELECT trigger, status, args, output_summary, error, agent_run_id IS NOT NULL
		FROM script_runs WHERE tenant_id = $1 ORDER BY started_at, id`, sw.tenant.ID)
	if err != nil {
		sw.t.Fatalf("listing script runs: %v", err)
	}
	defer rows.Close()
	var out []runRow
	for rows.Next() {
		var r runRow
		if err := rows.Scan(&r.Trigger, &r.Status, &r.Args, &r.Summary, &r.Error, &r.InAgentRun); err != nil {
			sw.t.Fatalf("scanning script run: %v", err)
		}
		out = append(out, r)
	}
	return out
}
