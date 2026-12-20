package agents

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/scripts"
	"github.com/mrdon/kit/internal/services"
)

// ScenarioScriptJobsBesideAgentSchedules: script jobs and agents'
// schedules are both jobs rows, and each keeps its own rules when the
// generic job tools are pointed at it. An agent's schedule is not
// rescheduled by update_job and takes no script fields; a script job is
// only ever scheduled through a confirmation card, so update_job does
// not move its schedule either.
func ScenarioScriptJobsBesideAgentSchedules(t *testing.T, f SandboxFactory) {
	sw := newScriptWorld(t, f)
	id := sw.approved("hello", "tenant", echoSource)
	cronOf := func(jobID uuid.UUID) (expr, desc string) {
		t.Helper()
		if err := sw.pool.QueryRow(sw.ctx, `SELECT cron_expr, description FROM jobs WHERE tenant_id = $1 AND id = $2`,
			sw.tenant.ID, jobID).Scan(&expr, &desc); err != nil {
			t.Fatalf("loading job: %v", err)
		}
		return expr, desc
	}
	scriptJobs := func() (n int) {
		t.Helper()
		if err := sw.pool.QueryRow(sw.ctx, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND job_type = 'script'`, sw.tenant.ID).Scan(&n); err != nil {
			t.Fatalf("counting script jobs: %v", err)
		}
		return n
	}

	// Scheduling a script is still gated: the call files a card and
	// creates nothing until its owner confirms.
	create := map[string]any{
		"description": "Nightly script", "cron_expr": "0 3 * * *", "script_id": id.String(),
		"script_args": map[string]any{"who": "pin"}, "output": map[string]any{"to": "memory", "key": "hello-out"},
	}
	if res := sw.tool(sw.admin, "create_job", create); !res.Halted || scriptJobs() != 0 {
		t.Fatalf("create_job for a script ran without a confirmed card: %q (%d jobs)", res.Output, scriptJobs())
	}
	scriptJob := sw.schedule(sw.admin, id, map[string]any{"who": "pin"}, map[string]any{"to": "memory", "key": "hello-out"})

	a := sw.agent("Reporter")
	binding := sw.bindSchedule(a.Name, salesTax)
	sched := sw.scheduleJob(binding)

	// The agent's schedule: update_job neither reschedules it nor gives
	// it script fields, on the tool surface and in the service the MCP
	// handler calls.
	out := sw.must(sw.admin, "update_job", map[string]any{"id": sched.ID.String(), "cron_expr": "*/5 * * * *"}, "update_trigger_binding")
	if strings.Contains(out, "Job updated") {
		t.Errorf("update_job rescheduled an agent's schedule: %s", out)
	}
	sw.must(sw.admin, "update_job", map[string]any{"id": sched.ID.String(), "script_args": map[string]any{"who": "x"}}, "apply only to a script job")
	sw.must(sw.admin, "update_job", map[string]any{"id": sched.ID.String(), "output": map[string]any{"to": "slack"}}, "apply only to a script job")
	err := services.NewJobService(sw.pool).Update(sw.ctx, sw.admin, sched.ID, services.UpdateInput{CronExpr: ptr("*/5 * * * *")})
	if reason, refused := services.JobScheduleRefusal(err); !refused || !strings.Contains(reason, "update_trigger_binding") {
		t.Errorf("JobService.Update rescheduling an agent's schedule: err = %v, want the refusal", err)
	}
	if expr, _ := cronOf(sched.ID); expr != "0 8 2 * *" {
		t.Errorf("the agent's schedule is now %q", expr)
	}

	// The script job: update_job does not move its schedule, with or
	// without a rename riding along, and files no card for it.
	cards := len(sw.pendingCards())
	for _, args := range []map[string]any{
		{"id": scriptJob.String(), "cron_expr": "* * * * *"},
		{"id": scriptJob.String(), "cron_expr": "* * * * *", "description": "RENAMED"},
		{"id": scriptJob.String(), "cron_expr": "* * * * *", "script_args": map[string]any{"who": "pin"}},
	} {
		res := sw.tool(sw.admin, "update_job", args)
		if res.Halted || !strings.Contains(res.Output, "schedule can't be changed with update_job") {
			t.Errorf("update_job %v on a script job = %q (halted %v), want the schedule refusal", args, res.Output, res.Halted)
		}
		_, handled, err := sw.all.Scripts.ScriptJobToolCall(sw.ctx, sw.admin, services.NewJobService(sw.pool), "update_job", args, services.ScriptJobDefaults{})
		if !handled || err == nil || !strings.Contains(err.Error(), "schedule can't be changed with update_job") {
			t.Errorf("ScriptJobToolCall %v = handled %v, err %v; want the schedule refusal", args, handled, err)
		}
	}
	if expr, desc := cronOf(scriptJob); expr != "0 3 * * *" || desc != "Nightly script" {
		t.Errorf("the script job is now %q on %q, want it untouched", desc, expr)
	}
	if n := len(sw.pendingCards()); n != cards {
		t.Errorf("a refused reschedule filed %d card(s)", n-cards)
	}
	err = services.NewJobService(sw.pool).Update(sw.ctx, sw.admin, scriptJob, services.UpdateInput{CronExpr: ptr("* * * * *")})
	if _, refused := services.JobScheduleRefusal(err); !refused {
		t.Errorf("JobService.Update rescheduling a script job: err = %v, want a refusal", err)
	}
	// Changing what it runs with still goes to a card.
	if res := sw.tool(sw.admin, "update_job", map[string]any{"id": scriptJob.String(), "script_args": map[string]any{"who": "new"}}); !res.Halted {
		t.Errorf("changing a script job's arguments should file a card, got %q", res.Output)
	}

	// Both still fire, each through its own runner.
	sw.fire(scriptJob)
	if m := sw.memory(sw.admin, "hello-out"); !strings.Contains(m, "hello pin") {
		t.Errorf("the script job did not run: %q (%+v)", m, sw.job(scriptJob))
	}
	sw.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Report written.", "outcome": OutcomeDone}))
	sw.fireAt(binding, lastFire(t, sw.world))
	sw.runDue()
	if run := sw.onlyRun(); run.Trigger != TriggerCode || run.Status != StatusCompleted {
		t.Errorf("the schedule trigger's task did not run: %+v", run)
	}
}

// ScenarioDeferralBesideTheLaneCap: the two-at-once cap on a workspace's
// scheduled scripts and the agent lane's per-tenant cap are separate
// limits and neither starves the other. Script jobs that find the script
// cap full give their claims back in the same tick, so nothing sits
// 'running' in the function lane; an agent's run due in that tick still
// runs; and a deferral or pause made under a claim that has since been
// recovered and taken again does not touch the row its new claim owns.
func ScenarioDeferralBesideTheLaneCap(t *testing.T, f SandboxFactory) {
	sw := newScriptWorld(t, f)
	id := sw.approved("hello", "tenant", echoSource)
	var jobs []uuid.UUID
	for range 3 {
		jobs = append(jobs, sw.schedule(sw.admin, id, map[string]any{"who": "x"}, map[string]any{"to": "memory", "key": "cap-out"}))
	}
	for range scripts.MaxScheduledRuns {
		sw.exec(`INSERT INTO script_runs (tenant_id, script_id, script_name, sha256, trigger, run_by, args)
			VALUES ($1, $2, 'hello', '', 'job', $3, '')`, sw.tenant.ID, id, sw.admin.UserID)
	}
	a := sw.agent("Promo Writer")
	sw.assign("Write a post", a.UserID)
	sw.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Written.", "outcome": OutcomeDone}))

	runs := len(sw.scriptRuns())
	sw.exec(`UPDATE jobs SET next_run_at = now() - interval '1 minute' WHERE tenant_id = $1 AND job_type = 'script'`, sw.tenant.ID)
	sw.runDue()

	var held, due int
	if err := sw.pool.QueryRow(sw.ctx, `
		SELECT count(*) FILTER (WHERE status <> 'active' OR claim_token IS NOT NULL OR claimed_at IS NOT NULL),
		       count(*) FILTER (WHERE next_run_at <= now())
		FROM jobs WHERE tenant_id = $1 AND job_type = 'script'`, sw.tenant.ID).Scan(&held, &due); err != nil {
		t.Fatalf("reading script jobs: %v", err)
	}
	if held != 0 || due != 0 || len(sw.scriptRuns()) != runs {
		t.Fatalf("after a tick at the script cap: %d job(s) still claimed, %d still due, %d new run(s); want every job deferred with its claim given back",
			held, due, len(sw.scriptRuns())-runs)
	}
	for _, j := range jobs {
		if st := sw.job(j); st.Failures != 0 || st.LastError != "" {
			t.Errorf("a deferred job was counted as failing: %+v", st)
		}
	}
	if run := sw.onlyRun(); run.Status != StatusCompleted {
		t.Errorf("the agent's run in the same tick = %s (%q), want completed: deferred scripts must not hold it back", run.Status, run.Error)
	}

	// A stale claim. The row is running under a newer claim; the old
	// run's deferral and pause land nowhere.
	stale, current := uuid.New(), uuid.New()
	sw.exec(`UPDATE jobs SET status = 'running', claim_token = $3, claimed_at = now() WHERE tenant_id = $1 AND id = $2`, sw.tenant.ID, jobs[0], current)
	claimOf := func() (status string, claim *uuid.UUID) {
		t.Helper()
		if err := sw.pool.QueryRow(sw.ctx, `SELECT status, claim_token FROM jobs WHERE tenant_id = $1 AND id = $2`,
			sw.tenant.ID, jobs[0]).Scan(&status, &claim); err != nil {
			t.Fatalf("reading job: %v", err)
		}
		return status, claim
	}
	for name, write := range map[string]func(*uuid.UUID) error{
		"DeferJob": func(c *uuid.UUID) error {
			return sw.all.Scripts.DeferJob(sw.ctx, sw.tenant.ID, jobs[0], c, time.Minute)
		},
		"PauseJob": func(c *uuid.UUID) error { return sw.all.Scripts.PauseJob(sw.ctx, sw.tenant.ID, jobs[0], c, "retired") },
	} {
		for _, c := range []*uuid.UUID{&stale, nil} {
			if err := write(c); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if status, claim := claimOf(); status != "running" || claim == nil || *claim != current {
				t.Fatalf("%s under claim %v moved a row another claim owns: status %s, claim %v", name, c, status, claim)
			}
		}
	}
	if err := sw.all.Scripts.DeferJob(sw.ctx, sw.tenant.ID, jobs[0], &current, time.Minute); err != nil {
		t.Fatalf("DeferJob: %v", err)
	}
	if status, claim := claimOf(); status != "active" || claim != nil {
		t.Errorf("the owning claim's deferral left status %s, claim %v; want active and unclaimed", status, claim)
	}
}
