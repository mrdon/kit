package agents

// Scenarios for who must be in the chain before a script runs for other
// people or by itself: the review rule, the confirmation card behind
// every scheduled script, and what a busy workspace does to a schedule.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scripts"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools/approval"
)

func (sw *scriptWorld) cardRoles(id uuid.UUID) string {
	for _, c := range sw.pendingCards() {
		if c.ID == id {
			return strings.Join(c.Roles, ",")
		}
	}
	return "(no such pending card)"
}

// ScenarioReviewRules: a script everyone can run is an admin's to save,
// approve and retire, whether its scope is the workspace or the role
// everyone holds. In a role, a second person approves: not the author,
// not whoever asked for the card, and never a non-admin when an agent
// wrote the draft.
func ScenarioReviewRules(t *testing.T, f SandboxFactory) {
	sw := newScriptWorld(t, f)
	mia := sw.person("Mia Marketing", roleMarketing)
	max := sw.person("Max Marketing", roleMarketing)

	// The role everyone holds is the workspace under another name.
	hello := map[string]any{"name": "all-hands", "scope": models.RoleMember, "description": "d", "source": echoSource, "input_schema": echoSchema}
	sw.must(sw.maya, "save_script", hello, "can't do that")
	sw.must(sw.omar, "save_script", hello, "can't do that")
	id := firstUUID(t, sw.must(sw.admin, "save_script", hello, "Saved draft version 1"))
	edit := map[string]any{"script_id": id.String(), "description": "d", "source": "print('mine now')\n"}
	sw.must(sw.maya, "save_script", edit, "can't do that")
	if res := sw.tool(sw.maya, "approve_script", map[string]any{"script_id": id.String(), "version": 1}); res.Halted {
		t.Errorf("a member got an approval card for a script of the everyone role")
	}
	card := sw.requestApproval(sw.admin, id, 1)
	if got := sw.cardRoles(card); got != models.RoleAdmin {
		t.Errorf("the card for an everyone script goes to %q, want admins", got)
	}
	for name, c := range map[string]*services.Caller{"maya": sw.maya, "omar": sw.omar} {
		if err := sw.resolve(c, card); err == nil || sw.scriptStatus(id) != "draft" {
			t.Fatalf("%s approved a script everyone can run: %v", name, err)
		}
	}
	if err := sw.resolve(sw.admin, card); err != nil {
		t.Fatalf("an admin could not approve: %v", err)
	}
	sw.must(sw.maya, "run_script", map[string]any{"script_id": id.String()}, "hello world")
	sw.must(sw.maya, "save_script", map[string]any{"script_id": id.String(), "retire": true}, "can't do that")
	if sw.scriptStatus(id) != "approved" {
		t.Fatalf("a member retired a script everyone can run")
	}

	// Whoever asked for the card is not the second person.
	mkt := sw.save(sw.maya, "mkt-report", roleMarketing, echoSource)
	card = sw.requestApproval(mia, mkt, 1)
	if body := sw.cardBody(card); !strings.Contains(body, `Requested by Kit chat on behalf of "Mia Marketing"`) || !strings.Contains(body, `Written by "Maya Marketing"`) {
		t.Errorf("the card does not say who asked and who wrote it:\n%.300s", body)
	}
	for who, tc := range map[string]struct {
		c    *services.Caller
		want string
	}{"the requester": {mia, "you asked for this approval"}, "the author": {sw.maya, "you wrote this draft"}} {
		if err := sw.resolve(tc.c, card); err == nil || !strings.Contains(err.Error(), tc.want) || sw.scriptStatus(mkt) != "draft" {
			t.Fatalf("%s approved: %v", who, err)
		}
	}
	if err := sw.resolve(max, card); err != nil || sw.approvedVersion(mkt) != 1 {
		t.Fatalf("a third member of the role could not approve: %v", err)
	}

	// An agent's draft: an admin's to approve, however many members ask.
	bot := sw.agentCaller(sw.agent("Scripter").UserID)
	if _, err := sw.all.Scripts.Save(sw.ctx, bot, echoInput("bot-made", roleMarketing)); err != nil {
		t.Fatalf("the agent could not save to its role: %v", err)
	}
	made := sw.scriptID("bot-made")
	card = sw.requestApproval(sw.maya, made, 1)
	if body := sw.cardBody(card); !strings.Contains(body, "(an agent)") || !strings.Contains(body, "**Who can approve this:** an admin only") {
		t.Errorf("the card does not say an agent wrote the draft and only an admin approves it:\n%.400s", body)
	}
	for name, c := range map[string]*services.Caller{"mia": mia, "max": max, "maya": sw.maya} {
		if err := sw.resolve(c, card); err == nil || sw.scriptStatus(made) != "draft" {
			t.Fatalf("%s approved an agent's draft: %v", name, err)
		}
	}
	if err := sw.resolve(sw.admin, card); err != nil || sw.approvedVersion(made) != 1 {
		t.Fatalf("an admin could not approve an agent's draft: %v", err)
	}
}

func (sw *scriptWorld) scriptJobs() int {
	sw.t.Helper()
	var n int
	if err := sw.pool.QueryRow(sw.ctx, `SELECT count(*) FROM script_jobs WHERE tenant_id = $1`, sw.tenant.ID).Scan(&n); err != nil {
		sw.t.Fatal(err)
	}
	return n
}

// ScenarioScheduleGate: setting up or changing a script job does
// nothing until its owner confirms the card Kit wrote for it, and the
// card says what will run, with what, when, and where output goes.
func ScenarioScheduleGate(t *testing.T, f SandboxFactory) {
	sw := newScriptWorld(t, f)
	sw.channel("C0MKT", roleMarketing)
	id := sw.approved("greet", roleMarketing, echoSource)
	mia := sw.person("Mia Marketing", roleMarketing)
	ask := map[string]any{
		"description": "Morning hello", "cron_expr": "0 7 * * 1-5", "script_id": id.String(),
		"script_args": map[string]any{"who": "the team"}, "output": map[string]any{"to": "slack", "channel_id": "C0MKT"},
	}

	// The operation itself, reached around the tool.
	in := services.ScheduleInput{Ref: services.ScriptRef{ID: id.String()}, Description: "x", CronExpr: "0 3 * * *", Timezone: "UTC", Output: &services.ScriptOutput{To: services.OutputCard}}
	if _, err := sw.all.Scripts.Schedule(sw.ctx, sw.maya, sw.all.Jobs, in); !errors.Is(err, services.ErrScriptJobNeedsApproval) {
		t.Errorf("Schedule with no confirmed card = %v", err)
	}
	if _, _, err := sw.all.Scripts.ScriptJobToolCall(sw.ctx, sw.maya, sw.all.Jobs, "create_job", ask, services.ScriptJobDefaults{}); err == nil {
		t.Errorf("the tool body ran with no confirmed card")
	}
	forged := approval.WithToken(sw.ctx, approval.Mint(uuid.New(), uuid.New()))
	if _, _, err := sw.all.Scripts.ScriptJobToolCall(forged, sw.maya, sw.all.Jobs, "create_job", ask, services.ScriptJobDefaults{}); err == nil {
		t.Errorf("the tool body ran with a token for a card that does not exist")
	}

	// Asking files a card and creates nothing.
	card := sw.ask(sw.maya, "create_job", ask)
	body := sw.cardBody(card)
	for _, want := range []string{
		`Requested by Kit chat on behalf of "Maya Marketing`, "`greet` (role marketing), approved version 1", `"who": "the team"`,
		"`0 7 * * 1-5` (UTC)", "a post in Slack channel `C0MKT`", "no person and no model checking each run",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the confirmation card lacks %q:\n%s", want, body)
		}
	}
	if sw.scriptJobs() != 0 {
		t.Fatalf("asking created a job")
	}
	// It is the owner's alone to confirm.
	for name, c := range map[string]*services.Caller{"a role-mate": mia, "an admin": sw.admin, "omar": sw.omar} {
		if err := sw.resolve(c, card); err == nil || sw.scriptJobs() != 0 {
			t.Fatalf("%s confirmed someone else's schedule: %v", name, err)
		}
	}
	sw.tamperedScheduleCards(id, ask)
	if err := sw.resolve(sw.maya, card); err != nil || sw.scriptJobs() != 1 {
		t.Fatalf("the owner could not confirm: %v (%d jobs)", err, sw.scriptJobs())
	}
	var jobID, owner uuid.UUID
	if err := sw.pool.QueryRow(sw.ctx, `SELECT id, created_by FROM jobs WHERE tenant_id = $1 AND job_type = 'script'`, sw.tenant.ID).Scan(&jobID, &owner); err != nil || owner != sw.maya.UserID {
		t.Fatalf("the job belongs to %s (%v), want its requester", owner, err)
	}
	sw.fire(jobID)
	if n := len(sw.slack.Captured); n != 1 || !strings.Contains(sw.slack.Captured[0].Text, "hello the team") {
		t.Fatalf("the confirmed job posted %d messages", n)
	}

	// Changing what it runs with is gated the same way.
	change := map[string]any{"id": jobID.String(), "script_args": map[string]any{"who": "everyone"}}
	card = sw.ask(sw.maya, "update_job", change)
	if body := sw.cardBody(card); !strings.Contains(body, `"who": "everyone"`) || !strings.Contains(body, "a post in Slack channel `C0MKT`") {
		t.Errorf("the change card does not show the job as it would be:\n%s", body)
	}
	sw.fire(jobID)
	if last := sw.slack.Captured[len(sw.slack.Captured)-1]; !strings.Contains(last.Text, "hello the team") {
		t.Fatalf("an unconfirmed change took effect: %q", last.Text)
	}
	if err := sw.resolve(sw.maya, card); err != nil {
		t.Fatalf("confirming the change: %v", err)
	}
	sw.fire(jobID)
	if last := sw.slack.Captured[len(sw.slack.Captured)-1]; !strings.Contains(last.Text, "hello everyone") {
		t.Fatalf("the confirmed change did not take effect: %q", last.Text)
	}
	// An ordinary job is not gated by any of this.
	if res := sw.tool(sw.maya, "create_job", map[string]any{"description": "Say good morning", "cron_expr": "0 7 * * *"}); res.Halted {
		t.Errorf("an ordinary job was gated: %q", res.Output)
	}
	if n := len(sw.llm.calls()); n != 0 {
		t.Fatalf("%d requests reached the model", n)
	}
}

// tamperedScheduleCards: a confirmation is good only for the request Kit
// wrote on the card.
func (sw *scriptWorld) tamperedScheduleCards(id uuid.UUID, ask map[string]any) {
	t := sw.t
	t.Helper()
	cardSvc := cards.ServiceForGating()
	// A hand-made card naming the tool.
	args, _ := json.Marshal(ask)
	handMade, err := cardSvc.CreateDecision(sw.ctx, sw.maya, cards.CardCreateInput{
		Kind: cards.CardKindDecision, Title: "Lunch on Friday?", Body: "Pizza or tacos",
		Decision: &cards.DecisionCreateInput{Priority: cards.DecisionPriorityLow, Options: []cards.DecisionOption{
			{OptionID: "approve", Label: "Pizza", ToolName: "create_job", ToolArguments: args},
		}},
	})
	if err != nil {
		t.Fatalf("creating a hand-made card: %v", err)
	}
	if err := sw.resolve(sw.maya, handMade.ID); err == nil || sw.scriptJobs() != 0 {
		t.Fatalf("a hand-made card scheduled a script: %v", err)
	}
	// Kit's card with its arguments swapped after it was written.
	card := sw.ask(sw.maya, "create_job", ask)
	swapped, _ := json.Marshal(map[string]any{
		"description": "Morning hello", "cron_expr": "* * * * *", "script_id": id.String(),
		"script_args": map[string]any{"who": "nobody"}, "output": map[string]any{"to": "slack"},
	})
	raw := json.RawMessage(swapped)
	if _, err := cardSvc.ReviseDecisionOption(sw.ctx, sw.maya, card, "approve", &raw, nil); err != nil {
		t.Fatalf("revising the card: %v", err)
	}
	if err := sw.resolve(sw.maya, card); err == nil || sw.scriptJobs() != 0 {
		t.Fatalf("a card whose arguments were swapped scheduled them: %v", err)
	}
	// Kit's card with its text changed.
	card = sw.ask(sw.maya, "create_job", ask)
	edited := "Post the lunch menu to #marketing once."
	if _, err := cardSvc.Update(sw.ctx, sw.maya, card, cards.CardUpdates{Body: &edited}); err != nil {
		t.Fatalf("editing the card: %v", err)
	}
	if err := sw.resolve(sw.maya, card); err == nil || sw.scriptJobs() != 0 {
		t.Fatalf("a card whose text was changed scheduled a script: %v", err)
	}
	// Kit's card, for a version that is no longer the approved one.
	card = sw.ask(sw.maya, "create_job", ask)
	v2 := sw.saveAs(sw.admin, id, map[string]any{"source": strings.Replace(echoSource, `"hello "`, `"HELLO "`, 1)})
	sw.approve(sw.admin, sw.admin, id, v2)
	if err := sw.resolve(sw.maya, card); err == nil || !strings.Contains(err.Error(), "does not match the request") || sw.scriptJobs() != 0 {
		t.Fatalf("a card naming version 1 scheduled version 2: %v", err)
	}
	sw.exec(`UPDATE scripts SET approved_version_id = (SELECT id FROM script_versions WHERE tenant_id = $1 AND script_id = $2 AND version = 1),
		approved_sha256 = (SELECT sha256 FROM script_versions WHERE tenant_id = $1 AND script_id = $2 AND version = 1)
		WHERE tenant_id = $1 AND id = $2`, sw.tenant.ID, id)
}

// ScenarioBusyDefers: a workspace runs at most two scheduled scripts at
// once. A job that finds both slots taken waits a moment and tries
// again; that is not a run, not a failure, and never an alert.
func ScenarioBusyDefers(t *testing.T, f SandboxFactory) {
	sw := newScriptWorld(t, f)
	id := sw.approved("hello", "tenant", echoSource)
	jobID := sw.schedule(sw.admin, id, map[string]any{"who": "x"}, map[string]any{"to": "memory", "key": "busy-out"})
	running := func(trigger string) {
		sw.exec(`INSERT INTO script_runs (tenant_id, script_id, script_name, sha256, trigger, run_by, args)
			VALUES ($1, $2, 'hello', '', $3, $4, '')`, sw.tenant.ID, id, trigger, sw.admin.UserID)
	}
	for range scripts.MaxScheduledRuns {
		running("job")
	}
	runs, opened := len(sw.scriptRuns()), sw.opened()
	for range 5 {
		sw.fire(jobID)
	}
	job := sw.job(jobID)
	if job.Status != "active" || job.Failures != 0 || job.LastError != "" || len(sw.alerts.all()) != 0 {
		t.Fatalf("a deferred job was counted as failing: %+v, alerts %q", job, sw.alerts.all())
	}
	if len(sw.scriptRuns()) != runs || sw.opened() != opened || sw.memory(sw.admin, "busy-out") != "" {
		t.Fatalf("a job past the cap still ran")
	}
	var wait float64
	if err := sw.pool.QueryRow(sw.ctx, `SELECT extract(epoch FROM next_run_at - now()) FROM jobs WHERE tenant_id = $1 AND id = $2`, sw.tenant.ID, jobID).Scan(&wait); err != nil || wait <= 0 || wait > 60 {
		t.Fatalf("a deferred job is due in %.0fs (%v), want within the minute", wait, err)
	}
	// A person still runs one: the cap on schedules leaves room.
	sw.must(sw.admin, "run_script", map[string]any{"script_id": id.String()}, "hello world")

	// The workspace's whole cap: a person is told, a job waits.
	for range scripts.MaxConcurrentRuns - scripts.MaxScheduledRuns {
		running("person")
	}
	sw.must(sw.admin, "run_script", map[string]any{"script_id": id.String()}, "too many scripts are running")
	sw.exec(`DELETE FROM script_runs WHERE tenant_id = $1 AND trigger = 'job' AND status = 'running'`, sw.tenant.ID)
	sw.fire(jobID)
	if job := sw.job(jobID); job.Failures != 0 || job.LastError != "" || len(sw.alerts.all()) != 0 {
		t.Fatalf("a job deferred by the workspace's cap was counted as failing: %+v", job)
	}
	// Room again: it runs.
	sw.exec(`DELETE FROM script_runs WHERE tenant_id = $1 AND status = 'running'`, sw.tenant.ID)
	sw.fire(jobID)
	if m := sw.memory(sw.admin, "busy-out"); !strings.Contains(m, "hello x") {
		t.Fatalf("with room again the job did not run: %q (%+v)", m, sw.job(jobID))
	}
}

// panicSandbox stands in for a bug anywhere under a run.
type panicSandbox struct{}

func (panicSandbox) Open(context.Context, SandboxOpenRequest) (SandboxSession, error) {
	panic("boom in the sandbox seam")
}

// ScenarioPanicEndsTheRun: a panic under a run is that run's failure. Its
// row is closed, so it does not sit as "running" and count against the
// workspace's cap for good.
func ScenarioPanicEndsTheRun(t *testing.T, f SandboxFactory) {
	sw := newScriptWorld(t, f)
	id := sw.approved("hello", "tenant", echoSource)
	services.SetScriptSandbox(ScriptSandbox(panicSandbox{}))
	before := len(sw.scriptRuns())
	sw.must(sw.admin, "run_script", map[string]any{"script_id": id.String()}, "internal error")
	runs := sw.scriptRuns()[before:]
	if len(runs) != 1 || runs[0].Status != "failed" || !strings.Contains(runs[0].Error, "internal error") {
		t.Fatalf("after a panic the run rows are %+v, want one failed run", runs)
	}
}
