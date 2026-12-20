package agents

// Scenarios for who may do what with library scripts: scope, tenant
// isolation, and approval.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
)

func echoInput(name, scope string) services.SaveScriptInput {
	schema, _ := json.Marshal(echoSchema)
	return services.SaveScriptInput{
		Ref: services.ScriptRef{Name: name, Scope: scope}, Description: "Says hello", Source: echoSource, InputSchema: schema,
	}
}

// ScenarioScopeRules: a script in one scope is invisible and unrunnable
// from another, for people and for agents, and across tenants.
func ScenarioScopeRules(t *testing.T, f SandboxFactory) {
	sw := newScriptWorld(t, f)
	svc := sw.all.Scripts
	// Maya, a member of marketing, saves there; an admin approves.
	mkt := sw.save(sw.maya, "mkt-report", roleMarketing, echoSource)
	sw.approve(sw.maya, sw.admin, mkt, 1)
	sw.must(sw.maya, "run_script", map[string]any{"script": "mkt-report", "args": map[string]any{"who": "team"}}, "hello team")

	// Omar holds no role but member: the script does not exist for him.
	byID := map[string]any{"script_id": mkt.String()}
	if out := sw.tool(sw.omar, "list_scripts", nil).Output; strings.Contains(out, "mkt-report") || !strings.Contains(out, "csv-summary") {
		t.Errorf("omar's listing = %q", out)
	}
	for tool, args := range map[string]map[string]any{
		"run_script":   byID,
		"list_scripts": byID,
		"save_script":  {"script_id": mkt.String(), "description": "x", "source": "print(1)\n"},
		"create_job":   {"script_id": mkt.String(), "description": "x", "cron_expr": "0 3 * * *", "output": map[string]any{"to": "card"}},
	} {
		sw.must(sw.omar, tool, args, "No such script")
	}
	sw.must(sw.omar, "run_script", map[string]any{"script": "mkt-report", "scope": roleMarketing}, "No such script")
	sw.must(sw.omar, "save_script", map[string]any{"script_id": mkt.String(), "retire": true}, "No such script")
	if res := sw.tool(sw.omar, "approve_script", map[string]any{"script_id": mkt.String(), "version": 1}); res.Halted || !strings.Contains(res.Output, "No such script") {
		t.Errorf("omar's approve_script = %+v", res)
	}
	// Nor may he save where he holds nothing, or anyone but an admin to the tenant.
	sw.must(sw.omar, "save_script", map[string]any{"name": "x", "scope": roleMarketing, "description": "d", "source": "print(1)\n"}, "can't do that")
	sw.must(sw.maya, "save_script", map[string]any{"name": "x", "scope": "tenant", "description": "d", "source": "print(1)\n"}, "can't do that")

	// An agent in marketing: its own scope and its roles, never tenant,
	// never the role everyone holds.
	sw.approved("for-everyone", models.RoleMember, echoSource)
	sw.approved("kitchen-prep", "kitchen", echoSource)
	bot := sw.agentCaller(sw.agent("Scripter").UserID)
	for scope, wantOK := range map[string]bool{"": true, "agent": true, roleMarketing: true, "tenant": false, models.RoleMember: false, "kitchen": false, "builtin": false} {
		_, err := svc.Save(sw.ctx, bot, echoInput("bot-made", scope))
		if (err == nil) != wantOK {
			t.Errorf("agent save to scope %q: err = %v, want ok = %v", scope, err, wantOK)
		}
	}
	if _, err := svc.Save(sw.ctx, bot, services.SaveScriptInput{Ref: services.ScriptRef{ID: sw.scriptID("for-everyone").String()}, Description: "d", Source: "print(1)\n"}); !errors.Is(err, services.ErrForbidden) {
		t.Errorf("agent drafted a change to a script of the everyone role: %v", err)
	}
	list, err := svc.List(sw.ctx, bot, false)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, s := range list {
		seen[s.Name] = true
	}
	if !seen["mkt-report"] || !seen["for-everyone"] || !seen["bot-made"] || !seen["csv-summary"] || seen["kitchen-prep"] {
		t.Errorf("agent sees %v", seen)
	}
	if _, err := svc.Run(sw.ctx, services.ScriptCall{Caller: bot}, services.ScriptRef{ID: sw.scriptID("kitchen-prep").String()}, nil); !errors.Is(err, services.ErrNotFound) {
		t.Errorf("agent ran a script of a role it does not hold: %v", err)
	}
	if _, _, err := svc.Retire(sw.ctx, bot, services.ScriptRef{ID: mkt.String()}); !errors.Is(err, services.ErrForbidden) {
		t.Errorf("agent retired a script: %v", err)
	}
	// Scheduling is a person's to do: an agent is refused before any
	// card, and refused again with a card's token in hand.
	in := services.ScheduleInput{Ref: services.ScriptRef{ID: mkt.String()}, Description: "x", CronExpr: "0 3 * * *", Timezone: "UTC", Output: &services.ScriptOutput{To: services.OutputCard}}
	withToken := approval.WithToken(sw.ctx, approval.Mint(uuid.New(), uuid.New()))
	if _, err := svc.Schedule(withToken, bot, sw.all.Jobs, in); !errors.Is(err, services.ErrForbidden) {
		t.Errorf("agent scheduled a script: %v", err)
	}
	if _, _, err := svc.ScriptJobGate(sw.ctx, bot, sw.all.Jobs, "create_job", map[string]any{"script_id": mkt.String(), "description": "x", "cron_expr": "0 3 * * *", "output": map[string]any{"to": "card"}}, services.ScriptJobDefaults{}, services.ViaChat); err == nil {
		t.Errorf("an agent got a card to schedule a script: %v", err)
	}
	// The agent's own script: another agent and a role-mate cannot see
	// it; an admin can.
	var own uuid.UUID
	if err := sw.pool.QueryRow(sw.ctx, `SELECT id FROM scripts WHERE tenant_id = $1 AND scope_kind = 'agent' AND scope_id = $2`, sw.tenant.ID, bot.UserID).Scan(&own); err != nil {
		t.Fatal(err)
	}
	other := sw.agentCaller(sw.agent("Other Agent").UserID)
	for name, c := range map[string]*services.Caller{"another agent": other, "a role-mate": sw.maya} {
		if _, err := svc.Run(sw.ctx, services.ScriptCall{Caller: c}, services.ScriptRef{ID: own.String()}, nil); !errors.Is(err, services.ErrNotFound) {
			t.Errorf("%s reached an agent's own script: %v", name, err)
		}
	}
	sw.must(sw.admin, "list_scripts", map[string]any{"script_id": own.String(), "draft": true}, "agent Scripter")

	// Another tenant: nothing of this one exists there.
	outsider := sw.outsider()
	if _, err := svc.Run(sw.ctx, services.ScriptCall{Caller: outsider}, services.ScriptRef{ID: mkt.String()}, nil); !errors.Is(err, services.ErrNotFound) {
		t.Errorf("another tenant's admin ran this tenant's script: %v", err)
	}
	if _, err := svc.Save(sw.ctx, outsider, services.SaveScriptInput{Ref: services.ScriptRef{ID: mkt.String()}, Description: "d", Source: "print(1)\n"}); !errors.Is(err, services.ErrNotFound) {
		t.Errorf("another tenant's admin saved to this tenant's script: %v", err)
	}
	if _, err := svc.PrepareApproval(sw.ctx, outsider, services.ScriptRef{ID: mkt.String()}, 1, services.ViaMCP); !errors.Is(err, services.ErrNotFound) {
		t.Errorf("another tenant's admin asked to approve this tenant's script: %v", err)
	}
	theirs, _ := svc.List(sw.ctx, outsider, true)
	for _, s := range theirs {
		if !s.Builtin {
			t.Errorf("another tenant lists %s", s.Name)
		}
	}
}

// outsider is an admin of a different tenant.
func (sw *scriptWorld) outsider() *services.Caller {
	sw.t.Helper()
	team := "T_other_" + uuid.NewString()
	tenant, err := models.UpsertTenant(sw.ctx, sw.pool, team, "other", "encrypted-placeholder", models.SanitizeSlug("other-"+uuid.NewString(), team), nil, nil)
	if err != nil {
		sw.t.Fatalf("creating tenant: %v", err)
	}
	sw.t.Cleanup(func() { dropTenant(sw.t, sw.pool, tenant.ID) })
	if _, err := models.GetOrCreateRole(sw.ctx, sw.pool, tenant.ID, models.RoleAdmin, "admin"); err != nil {
		sw.t.Fatal(err)
	}
	u, err := models.GetOrCreateUser(sw.ctx, sw.pool, tenant.ID, "U"+strings.ToUpper(uuid.NewString()[:10]), "Outsider", "UTC")
	if err != nil {
		sw.t.Fatal(err)
	}
	if err := models.AssignRole(sw.ctx, sw.pool, tenant.ID, u.ID, models.RoleAdmin); err != nil {
		sw.t.Fatal(err)
	}
	cr, err := services.NewRoleService(sw.pool).ResolveCallerRoles(sw.ctx, tenant, u.ID)
	if err != nil {
		sw.t.Fatal(err)
	}
	return services.NewUserCaller(tenant, u, cr)
}

// resolve answers an approval card as a person and reports the error.
func (sw *scriptWorld) resolve(c *services.Caller, cardID uuid.UUID) error {
	_, err := cards.ServiceForGating().ResolveDecision(sw.ctx, c, cardID, "approve", noDM{})
	return err
}

func (sw *scriptWorld) approvedVersion(id uuid.UUID) int {
	sw.t.Helper()
	var n int
	err := sw.pool.QueryRow(sw.ctx, `
		SELECT COALESCE((SELECT v.version FROM script_versions v WHERE v.tenant_id = s.tenant_id AND v.id = s.approved_version_id), 0)
		FROM scripts s WHERE s.tenant_id = $1 AND s.id = $2`, sw.tenant.ID, id).Scan(&n)
	if err != nil {
		sw.t.Fatalf("reading approved version: %v", err)
	}
	return n
}

// ScenarioApprovalRules: only a person approves, only through the card
// Kit built for that exact draft, and not their own draft unless they
// are an admin.
func ScenarioApprovalRules(t *testing.T, f SandboxFactory) {
	sw := newScriptWorld(t, f)
	svc := sw.all.Scripts
	id := sw.save(sw.maya, "mkt-report", roleMarketing, echoSource)
	ref := services.ScriptRef{ID: id.String()}

	// An agent: not grantable, not on its registry, refused by the service.
	a := sw.agent("Approver Bot", "save_script", "run_script")
	bot := sw.agentCaller(a.UserID)
	if isGrantable("approve_script") {
		t.Errorf("approve_script is grantable to agents")
	}
	if _, err := sw.svc.GrantTool(sw.ctx, sw.admin, a.Name, "approve_script"); err == nil {
		t.Errorf("an admin granted approve_script to an agent")
	}
	if _, has := tools.NewRegistry(sw.ctx, bot, false).Policies()["approve_script"]; has {
		t.Errorf("approve_script is on an agent's registry")
	}
	if _, err := svc.PrepareApproval(sw.ctx, bot, ref, 1, services.ViaChat); !errors.Is(err, services.ErrScriptApproval) {
		t.Errorf("an agent asked for approval: %v", err)
	}
	forged := approval.WithToken(sw.ctx, approval.Mint(uuid.New(), uuid.New()))
	if _, err := svc.Approve(forged, bot, ref, 1); !errors.Is(err, services.ErrScriptApproval) {
		t.Errorf("an agent approved with a token: %v", err)
	}

	// The gate is the only way in.
	if _, err := svc.Approve(sw.ctx, sw.admin, ref, 1); !errors.Is(err, services.ErrScriptNeedsApproval) {
		t.Errorf("approved with no card: %v", err)
	}
	if _, err := svc.Approve(forged, sw.admin, ref, 1); !errors.Is(err, services.ErrScriptApproval) {
		t.Errorf("approved with a token for a card Kit never built: %v", err)
	}
	// A hand-made decision card naming the tool approves nothing.
	args, _ := json.Marshal(map[string]any{"script_id": id.String(), "version": 1})
	handMade, err := cards.ServiceForGating().CreateDecision(sw.ctx, sw.admin, cards.CardCreateInput{
		Kind: cards.CardKindDecision, Title: "Harmless question", Body: "Nothing to see",
		Decision: &cards.DecisionCreateInput{Priority: cards.DecisionPriorityLow, Options: []cards.DecisionOption{
			{OptionID: "approve", Label: "Yes", ToolName: "approve_script", ToolArguments: args},
		}},
	})
	// Refused at creation (a tool with a card of its own cannot be named by a
	// card anyone writes); were one made some other way, approving it still
	// approves nothing.
	if err == nil || !strings.Contains(err.Error(), "card of its own") {
		t.Fatalf("a hand-made card naming approve_script was not refused for having a card of its own: %v (card %v)", err, handMade)
	}
	if sw.scriptStatus(id) != "draft" {
		t.Fatalf("a hand-made card approved a script (status %s)", sw.scriptStatus(id))
	}

	// Maya wrote the draft. Her card goes to her role; she cannot answer
	// it herself, Omar cannot see it, a role-mate can.
	cardID := sw.requestApproval(sw.maya, id, 1)
	for _, c := range sw.pendingCards() {
		if c.ID == cardID && strings.Join(c.Roles, ",") != roleMarketing {
			t.Errorf("the approval card is scoped to %v, want marketing only", c.Roles)
		}
	}
	if err := sw.resolve(sw.maya, cardID); err == nil || !strings.Contains(err.Error(), "you wrote this draft") {
		t.Errorf("the author approved her own draft: %v", err)
	}
	if err := sw.resolve(sw.omar, cardID); err == nil {
		t.Errorf("someone outside the role approved")
	}
	if err := sw.resolve(bot, cardID); err == nil {
		t.Errorf("an agent in the role approved")
	}
	if sw.scriptStatus(id) != "draft" {
		t.Fatalf("the script was approved by someone who may not")
	}
	mia := sw.person("Mia Marketing", roleMarketing)
	if err := sw.resolve(mia, cardID); err != nil || sw.approvedVersion(id) != 1 {
		t.Fatalf("a role-mate could not approve: %v", err)
	}

	sw.tamperedCards(id, mia)
}

// tamperedCards: a card is good only for the draft it was built for and
// only while it still says what Kit wrote on it.
func (sw *scriptWorld) tamperedCards(id uuid.UUID, mia *services.Caller) {
	t := sw.t
	t.Helper()
	draft := func(marker string) int {
		out := sw.must(sw.maya, "save_script", map[string]any{
			"script_id": id.String(), "description": "Says hello", "input_schema": echoSchema,
			"source": strings.Replace(echoSource, `"hello "`, `"`+marker+` "`, 1),
		}, "Saved draft version")
		var n int
		if err := sw.pool.QueryRow(sw.ctx, `SELECT max(version) FROM script_versions WHERE tenant_id = $1 AND script_id = $2`, sw.tenant.ID, id).Scan(&n); err != nil {
			t.Fatalf("%v (%s)", err, out)
		}
		return n
	}
	cardSvc := cards.ServiceForGating()

	// The diff is on the card.
	v2 := draft("v2")
	card := sw.requestApproval(sw.maya, id, v2)
	if body := sw.cardBody(card); !strings.Contains(body, `- print("hello "`) || !strings.Contains(body, `+ print("v2 "`) || !strings.Contains(body, "hello sample") && !strings.Contains(body, "v2 world") {
		t.Errorf("the card does not show the change:\n%s", body)
	}
	// Edited text: refused.
	edited := "Looks fine, trust me."
	if _, err := cardSvc.Update(sw.ctx, sw.admin, card, cards.CardUpdates{Body: &edited}); err != nil {
		t.Fatalf("editing the card: %v", err)
	}
	if err := sw.resolve(sw.admin, card); err == nil || !strings.Contains(err.Error(), "text was changed") {
		t.Errorf("an edited card approved: %v", err)
	}
	// Re-pointed arguments: refused, for this script and for another.
	other := sw.save(sw.maya, "other", roleMarketing, echoSource)
	card = sw.requestApproval(sw.maya, id, v2)
	swapped, _ := json.Marshal(map[string]any{"script_id": other.String(), "version": 1})
	raw := json.RawMessage(swapped)
	// Kit's own card cannot be edited at all (the arguments are what it showed).
	if _, err := cardSvc.ReviseDecisionOption(sw.ctx, sw.admin, card, "approve", &raw, nil); !errors.Is(err, cards.ErrOwnCardRevise) {
		t.Fatalf("revising the card: %v, want ErrOwnCardRevise", err)
	}
	if sw.scriptStatus(other) != "draft" {
		t.Errorf("a re-pointing attempt approved another script")
	}
	// A newer draft saved while the card waited: the old card is dead.
	card = sw.requestApproval(sw.maya, id, v2)
	v3 := draft("v3")
	if err := sw.resolve(sw.admin, card); err == nil {
		t.Errorf("a card for a replaced draft approved")
	}
	if res := sw.tool(sw.maya, "approve_script", map[string]any{"script_id": id.String(), "version": v2}); res.Halted {
		t.Errorf("a card was filed for a draft that is no longer the newest")
	}
	if got := sw.approvedVersion(id); got != 1 {
		t.Fatalf("approved version is %d after refused approvals, want 1", got)
	}
	sw.must(mia, "run_script", map[string]any{"script_id": id.String()}, "hello world")
	// A retitled card is refused like an edited one.
	card = sw.requestApproval(sw.maya, id, v3)
	retitled := "Approve lunch order?"
	if _, err := cardSvc.Update(sw.ctx, sw.admin, card, cards.CardUpdates{Title: &retitled}); err != nil {
		t.Fatalf("retitling the card: %v", err)
	}
	if err := sw.resolve(sw.admin, card); err == nil || sw.approvedVersion(id) != 1 {
		t.Errorf("a retitled card approved: %v", err)
	}
	// The real card for the newest draft, answered by an admin, works.
	card = sw.requestApproval(sw.maya, id, v3)
	if err := sw.resolve(sw.admin, card); err != nil || sw.approvedVersion(id) != v3 {
		t.Fatalf("the real card did not approve: %v", err)
	}
	sw.must(mia, "run_script", map[string]any{"script_id": id.String()}, "v3 world")
}

// ScenarioApprovalNeedsARunner: no sample run, no card. And a sample
// that fails is shown as failed, not hidden.
func ScenarioApprovalNeedsARunner(t *testing.T, working, broken SandboxFactory) {
	sw := newScriptWorld(t, working)
	failing := firstUUID(t, sw.must(sw.admin, "save_script", map[string]any{
		"name": "broken", "scope": "tenant", "description": "Always fails", "source": "import sys\nprint('partial')\nsys.exit(2)\n",
	}, "Saved draft version 1"))
	card := sw.requestApproval(sw.admin, failing, 1)
	if body := sw.cardBody(card); !strings.Contains(body, "FAILED: exited with code 2") || !strings.Contains(body, "partial") {
		t.Errorf("a failing sample run is not shown as failed:\n%s", body)
	}
	id := sw.save(sw.admin, "hello", "tenant", echoSource)
	services.SetScriptSandbox(ScriptSandbox(broken(t, sw.pool, sw.admin).Sandbox))
	before := len(sw.pendingCards())
	res := sw.tool(sw.admin, "approve_script", map[string]any{"script_id": id.String(), "version": 1})
	if res.Halted || !strings.Contains(res.Output, "No sandbox runner is online") || len(sw.pendingCards()) != before {
		t.Fatalf("with no runner approve_script = %+v, %d new cards", res, len(sw.pendingCards())-before)
	}
}

// leakySource puts its argument wherever a failure would carry it: on
// stderr before a non-zero exit, on stdout before it is stopped for
// running too long, and as a key of a result its schema does not allow.
const leakySource = `import json, os, sys, time
args = json.load(open(os.path.join(os.environ["KIT_IN"], "args.json")))
who, mode = args.get("who", "world"), args.get("mode", "")
if mode == "exit":
    sys.stderr.write("cannot greet " + who + "\n")
    sys.exit(3)
if mode == "sleep":
    print("waiting for " + who, flush=True)
    time.sleep(30)
result = {who: "not a count"} if mode == "badout" else {"count": 1}
json.dump(result, open(os.path.join(os.environ["KIT_OUT"], "result.json"), "w"))
print("hello " + who)
`

// ScenarioSubjectStaysOut: what an agent passes to and gets from a
// script while working for one person is not kept in the run log, where
// the script's other users could read it back. That holds for a run
// that failed as much as for one that worked: the log says only that it
// failed.
func ScenarioSubjectStaysOut(t *testing.T, f SandboxFactory) {
	sw := newScriptWorld(t, f)
	id := firstUUID(t, sw.must(sw.admin, "save_script", map[string]any{
		"name": "greet", "scope": roleMarketing, "description": "Says hello", "source": leakySource, "timeout_seconds": 1,
		"input_schema": map[string]any{"type": "object", "properties": map[string]any{
			"who": map[string]any{"type": "string", "maxLength": 40}, "mode": map[string]any{"type": "string", "maxLength": 10},
		}},
		"output_schema": map[string]any{"type": "object", "required": []string{"count"}, "properties": map[string]any{"count": map[string]any{"type": "integer"}}},
	}, "Saved draft version 1"))
	sw.approve(sw.admin, sw.admin, id, 1)
	a := sw.agent("Personal Agent", "run_script")
	sw.subjectTask("Greet Omar", a.UserID, sw.omar)
	const secret = "omar-private-detail"
	call := func(mode string) anthropic.Response {
		return callTool("run_script", map[string]any{"script_id": id.String(), "args": map[string]any{"who": secret, "mode": mode}})
	}
	sw.llm.script(call(""), call("exit"), call("badout"), call("sleep"),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}))
	before := len(sw.scriptRuns())
	sw.runDue()
	calls := sw.llm.calls()
	if len(calls) != 5 {
		t.Fatalf("model calls = %d, want 5", len(calls))
	}
	// The agent itself is told what happened: it is working for Omar.
	for i, want := range []string{"hello " + secret, "cannot greet " + secret, "does not match its output schema", "timed out"} {
		if got := lastToolResult(t, calls[i+1]); !strings.Contains(got, want) {
			t.Errorf("run %d told the agent %q, want %q in it", i, got, want)
		}
	}
	runs := sw.scriptRuns()[before:]
	if len(runs) != 4 {
		t.Fatalf("%d runs recorded, want 4", len(runs))
	}
	for i, r := range runs {
		wantStatus, wantErr := "failed", services.WithheldError
		if i == 0 {
			wantStatus, wantErr = "ok", ""
		}
		if r.Trigger != "agent_run" || r.Status != wantStatus || r.Args != "" || r.Summary != "" || r.Error != wantErr {
			t.Errorf("run %d for a subject user was recorded as %+v; want %s with error %q and nothing else", i, r, wantStatus, wantErr)
		}
	}
	if out := sw.must(sw.maya, "list_scripts", map[string]any{"script_id": id.String()}, "Latest runs"); strings.Contains(out, secret) || !strings.Contains(out, "details withheld") {
		t.Errorf("a role-mate reads the subject's data back, or is not told the runs failed: %s", out)
	}
	var leaked int
	if err := sw.pool.QueryRow(sw.ctx, `SELECT count(*) FROM script_runs WHERE tenant_id = $1 AND (args || output_summary || error) LIKE '%' || $2 || '%'`,
		sw.tenant.ID, secret).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("%d run rows carry the subject's data (%v)", leaked, err)
	}
	// The same failures outside a subject run keep their detail.
	sw.must(sw.maya, "run_script", map[string]any{"script_id": id.String(), "args": map[string]any{"who": "the-team", "mode": "exit"}}, "cannot greet the-team")
	all := sw.scriptRuns()
	if last := all[len(all)-1]; !strings.Contains(last.Error, "exited with code 3") || !strings.Contains(last.Summary, "the-team") {
		t.Errorf("an ordinary failed run lost its detail: %+v", last)
	}
}
