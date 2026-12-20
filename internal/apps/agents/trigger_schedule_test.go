package agents

// The schedule trigger kind: each binding is a jobs row that opens one
// task per period, with no model call.

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/schedkind"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
	"github.com/mrdon/kit/internal/services"
)

const salesTax = `{"cron":"0 8 2 * *","title":"Colorado sales tax: {month_name} {year}","description":"File for {month}/{year}.","priority":"high","due_days":18}`

func (w *world) bindSchedule(agent, settings string) *TriggerBinding {
	w.t.Helper()
	b, err := w.svc.CreateBinding(w.ctx, w.admin, BindingInput{
		Kind: schedkind.KindName, Agent: ptr(agent), Role: ptr(roleMarketing), Settings: json.RawMessage(settings),
	})
	if err != nil {
		w.t.Fatalf("binding a schedule: %v", err)
	}
	return b
}

func (w *world) scheduleJob(b *TriggerBinding) *models.Job {
	w.t.Helper()
	j, err := models.GetTriggerScheduleJob(w.ctx, w.pool, w.tenant.ID, b.ID)
	if err != nil || j == nil {
		w.t.Fatalf("the binding has no job: %v", err)
	}
	return j
}

// fireAt makes the binding's job due at an instant and runs it once.
func (w *world) fireAt(b *TriggerBinding, at time.Time) {
	w.t.Helper()
	if _, err := w.pool.Exec(w.ctx, `UPDATE jobs SET next_run_at = $3 WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, w.scheduleJob(b).ID, at); err != nil {
		w.t.Fatalf("making the job due: %v", err)
	}
	if err := scheduler.RunJobNow(w.ctx, w.scheduleJob(b)); err != nil {
		w.t.Fatalf("running the job: %v", err)
	}
}

type openedTask struct {
	Title, Priority string
	Due             *time.Time
	Role            string
}

func (w *world) bindingTasks(b *TriggerBinding) []openedTask {
	w.t.Helper()
	rows, err := w.pool.Query(w.ctx, `
		SELECT t.title, t.priority, t.due_date FROM app_tasks t
		WHERE t.tenant_id = $1 AND t.trigger_binding_id = $2 ORDER BY t.title`, w.tenant.ID, b.ID)
	if err != nil {
		w.t.Fatalf("listing tasks: %v", err)
	}
	defer rows.Close()
	var out []openedTask
	for rows.Next() {
		var o openedTask
		if err := rows.Scan(&o.Title, &o.Priority, &o.Due); err != nil {
			w.t.Fatalf("scanning: %v", err)
		}
		out = append(out, o)
	}
	return out
}

// freeze stands the schedule clock at the 2nd of March 2026, 8:05 in the
// tenant's timezone: a test about which period a firing names needs one.
func (w *world) freeze() time.Time {
	w.t.Helper()
	loc, err := time.LoadLocation(w.tenant.Timezone)
	if err != nil {
		w.t.Fatalf("tenant timezone: %v", err)
	}
	old := scheduleNow
	now := time.Date(2026, 3, 2, 8, 5, 0, 0, loc)
	scheduleNow = func() time.Time { return now }
	w.t.Cleanup(func() { scheduleNow = old })
	return time.Date(2026, 3, 2, 8, 0, 0, 0, loc)
}

// lastFire is the latest cron instant that is not in the future.
func lastFire(t *testing.T, w *world) time.Time {
	t.Helper()
	at := tenantNow(t, w).AddDate(0, -2, 0)
	for {
		next, err := models.NextCronRun("0 8 2 * *", w.tenant.Timezone, at)
		if err != nil || next.After(time.Now()) {
			return at
		}
		at = next
	}
}

func obj(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func tenantNow(t *testing.T, w *world) time.Time {
	t.Helper()
	loc, err := time.LoadLocation(w.tenant.Timezone)
	if err != nil {
		t.Fatalf("tenant timezone %q: %v", w.tenant.Timezone, err)
	}
	return time.Now().In(loc)
}

func TestSchedule_ColoradoSalesTax(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, salesTax)

	job := w.scheduleJob(b)
	if job.JobType != models.JobTypeTriggerSchedule || job.Lane != models.JobLaneFunction || job.Status != models.JobStatusActive ||
		job.CronExpr != "0 8 2 * *" || job.Timezone != w.tenant.Timezone || !job.NextRunAt.After(time.Now()) {
		t.Fatalf("job = %+v, want an active function-lane trigger_schedule job on the cron in the tenant's timezone", job)
	}

	march := w.freeze()
	w.fireAt(b, march)

	got := w.bindingTasks(b)
	if len(got) != 1 || got[0].Title != "Colorado sales tax: March 2026" || got[0].Priority != "high" {
		t.Fatalf("tasks = %+v, want the March task at high priority", got)
	}
	if got[0].Due == nil || got[0].Due.Format("2006-01-02") != "2026-03-20" {
		t.Errorf("due = %v, want the 20th", got[0].Due)
	}
	if len(w.runs()) != 1 {
		t.Errorf("runs = %d, want the agent woken once", len(w.runs()))
	}
	if j := w.scheduleJob(b); j.LastError != nil || !j.NextRunAt.Equal(march.AddDate(0, 1, 0)) || j.Status != models.JobStatusActive {
		t.Errorf("job after firing: %+v", j)
	}
}

func TestSchedule_RefireAndCatchUpNeverDuplicate(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, salesTax)

	// A re-fire of the same instant (a crash before the job was released).
	at := lastFire(t, w)
	w.fireAt(b, at)
	w.fireAt(b, at)
	if n := len(w.bindingTasks(b)); n != 1 {
		t.Fatalf("tasks = %d after the same instant fired twice, want 1", n)
	}

	// Down for four months: every missed fire is made up, once, none twice.
	start := tenantNow(t, w).AddDate(0, -4, 0)
	want := 0
	for i, next := 0, start; i < 100; i++ {
		if next.After(time.Now()) {
			break
		}
		want++
		next, _ = models.NextCronRun("0 8 2 * *", w.tenant.Timezone, next)
	}
	w.fireAt(b, start)
	got := w.bindingTasks(b)
	titles := map[string]bool{}
	for _, g := range got {
		titles[g.Title] = true
	}
	// The earlier re-fire's month may be among them, and is not repeated.
	if len(got) != len(titles) || len(got) < want || len(got) > want+1 {
		t.Fatalf("tasks = %d (%d distinct) after catching up %d fires", len(got), len(titles), want)
	}
	if j := w.scheduleJob(b); !j.NextRunAt.After(time.Now()) {
		t.Errorf("next run %v is not in the future", j.NextRunAt)
	}
	before := len(got)
	w.fireAt(b, start) // the whole stretch again
	if n := len(w.bindingTasks(b)); n != before {
		t.Errorf("tasks = %d after making the same stretch up again, want %d", n, before)
	}
}

func TestSchedule_DoesNotWaitForThePreviousPeriod(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, salesTax)
	march := w.freeze()
	w.fireAt(b, march.AddDate(0, -2, 0)) // catches up January and February: the 2nd of each
	if got := w.bindingTasks(b); len(got) != 3 {
		t.Errorf("tasks = %+v, want each month's task opened beside the others", got)
	}
}

func TestSchedule_DisableDeleteAndEditKeepTheJobInStep(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, salesTax)
	id := w.scheduleJob(b).ID

	if _, err := w.svc.UpdateBinding(w.ctx, w.admin, b.ID, BindingInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disabling: %v", err)
	}
	if j := w.scheduleJob(b); j.Status != models.JobStatusInactive {
		t.Errorf("disabled binding's job is %q, want inactive", j.Status)
	}
	claimed, err := models.ClaimDueTasksForTenant(w.ctx, w.pool, w.tenant.ID, models.JobLaneFunction, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range claimed {
		if j.ID == id {
			t.Error("a paused schedule was claimed")
		}
	}

	if _, err := w.svc.UpdateBinding(w.ctx, w.admin, b.ID, BindingInput{
		Enabled: ptr(true), Settings: json.RawMessage(`{"cron":"30 9 * * 1","title":"Weekly review {date}"}`),
	}); err != nil {
		t.Fatalf("re-enabling with a new cron: %v", err)
	}
	if j := w.scheduleJob(b); j.Status != models.JobStatusActive || j.CronExpr != "30 9 * * 1" || !j.NextRunAt.After(time.Now()) ||
		!strings.Contains(j.Description, "Weekly review") {
		t.Errorf("job after the edit: %+v", j)
	}

	if err := w.svc.DeleteBinding(w.ctx, w.admin, b.ID); err != nil {
		t.Fatalf("deleting: %v", err)
	}
	if j, _ := models.GetJob(w.ctx, w.pool, w.tenant.ID, id); j != nil {
		t.Error("deleting the binding left its job")
	}
}

func TestSchedule_JobWithoutItsBindingRetires(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, salesTax)
	if _, err := deleteBinding(w.ctx, w.pool, w.tenant.ID, b.ID); err != nil { // a cascade that bypassed the hook
		t.Fatal(err)
	}
	w.fireAt(&TriggerBinding{ID: b.ID, TenantID: b.TenantID}, time.Now().Add(-time.Hour))
	j, _ := models.GetTriggerScheduleJob(w.ctx, w.pool, w.tenant.ID, b.ID)
	if j == nil || j.Status != models.JobStatusInactive || j.LastError == nil || !strings.Contains(*j.LastError, "deleted") {
		t.Errorf("orphan job = %+v, want it parked with the reason", j)
	}
}

func TestSchedule_RefusedFiringKeepsItsPeriodUntilTheAgentIsBack(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, salesTax)
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disabling the agent: %v", err)
	}
	at := lastFire(t, w)
	w.fireAt(b, at)
	if n := len(w.bindingTasks(b)); n != 0 || len(w.runs()) != 0 {
		t.Errorf("a refused binding opened %d tasks and %d runs", n, len(w.runs()))
	}
	if got := w.bindingNow(b.ID); got.Status != bindingRefused || !strings.Contains(got.LastError, "disabled") {
		t.Errorf("binding = %q / %q, want refused because the agent is disabled", got.Status, got.LastError)
	}
	j := w.scheduleJob(b)
	cfg, _ := j.TriggerScheduleConfigOf()
	if cfg.ResumeAt == nil || !cfg.ResumeAt.Equal(at) || j.LastError == nil || !strings.Contains(*j.LastError, "disabled") ||
		j.NextRunAt.Before(time.Now().Add(refusedRetryAfter-time.Minute)) {
		t.Fatalf("job = next %v resume %v error %v, want it to keep %v and retry in an hour with the reason", j.NextRunAt, cfg.ResumeAt, j.LastError, at)
	}

	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{Enabled: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.RunJobNow(w.ctx, w.scheduleJob(b)); err != nil {
		t.Fatal(err)
	}
	got := w.bindingTasks(b)
	if len(got) != 1 || !strings.Contains(got[0].Title, strconv.Itoa(at.Year())) {
		t.Errorf("tasks = %+v, want the period that was refused", got)
	}
	if cfg, _ := w.scheduleJob(b).TriggerScheduleConfigOf(); cfg.ResumeAt != nil {
		t.Error("the resume point should be cleared once the firing worked")
	}
}

// failOpens makes every code-trigger open fail before it writes anything,
// until the test ends or the returned func is called.
func failOpens(t *testing.T) (restore func()) {
	t.Helper()
	old := task.OnAgentWork.CheckCode
	task.OnAgentWork.CheckCode = func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (string, error) {
		return "", errors.New("the database is having a moment")
	}
	restore = func() { task.OnAgentWork.CheckCode = old }
	t.Cleanup(restore)
	return restore
}

func TestSchedule_FailedFiringResumesFromItsInstant(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, salesTax)
	start := tenantNow(t, w).AddDate(0, -3, 0).Truncate(time.Second)
	want := 0
	for next := start; !next.After(time.Now()); want++ {
		next, _ = models.NextCronRun("0 8 2 * *", w.tenant.Timezone, next)
	}

	restore := failOpens(t)
	w.fireAt(b, start) // three months down, and the first firing fails
	j := w.scheduleJob(b)
	cfg, _ := j.TriggerScheduleConfigOf()
	if len(w.bindingTasks(b)) != 0 || cfg.ResumeAt == nil || !cfg.ResumeAt.Equal(start) || j.LastError == nil ||
		j.NextRunAt.After(time.Now().Add(retryAfter+time.Minute)) {
		t.Fatalf("after the failure: tasks %d resume %v error %v next %v", len(w.bindingTasks(b)), cfg.ResumeAt, j.LastError, j.NextRunAt)
	}

	restore()
	if err := scheduler.RunJobNow(w.ctx, w.scheduleJob(b)); err != nil { // the retry, minutes later
		t.Fatal(err)
	}
	got := w.bindingTasks(b)
	if len(got) != want {
		t.Errorf("tasks = %d after the retry, want every one of the %d missed periods", len(got), want)
	}
	j = w.scheduleJob(b)
	cfg, _ = j.TriggerScheduleConfigOf()
	if cfg.ResumeAt != nil || j.LastError != nil || !j.NextRunAt.After(time.Now()) {
		t.Errorf("after the retry: resume %v error %v next %v", cfg.ResumeAt, j.LastError, j.NextRunAt)
	}
}

func TestSchedule_RetryAfterQuarterEndNamesTheQuarterEndDay(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, `{"cron":"58 23 * * *","title":"Close out {date}"}`)
	old := scheduleNow
	t.Cleanup(func() { scheduleNow = old })
	scheduleNow = func() time.Time { return time.Date(2026, 3, 31, 23, 59, 30, 0, time.UTC) }
	restore := failOpens(t)
	w.fireAt(b, time.Date(2026, 3, 31, 23, 58, 0, 0, time.UTC))
	restore()

	scheduleNow = func() time.Time { return time.Date(2026, 4, 1, 0, 4, 0, 0, time.UTC) } // the retry
	if err := scheduler.RunJobNow(w.ctx, w.scheduleJob(b)); err != nil {
		t.Fatal(err)
	}
	got := w.bindingTasks(b)
	if len(got) != 1 || got[0].Title != "Close out 2026-03-31" {
		t.Errorf("tasks = %+v, want the March 31 period, not the day the retry ran", got)
	}
}

func TestSchedule_CatchUpMakesUpTheLatestInstants(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 30, 0, 0, time.UTC)
	due, next, err := dueInstants("0 * * * *", "UTC", now.Add(-200*time.Hour), now)
	if err != nil || len(due) != maxCatchUp {
		t.Fatalf("due %d (%v), want %d", len(due), err, maxCatchUp)
	}
	if last := due[len(due)-1]; !last.Equal(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)) || !next.Equal(time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)) {
		t.Errorf("last %v next %v, want the latest instant made up and 13:00 next", last, next)
	}
}

func TestSchedule_UsesTheTenantsTimezoneAtFireTime(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, `{"cron":"0 20 * * *","title":"Close out {date}"}`)
	if _, err := w.pool.Exec(w.ctx, `UPDATE tenants SET timezone = 'America/Denver' WHERE id = $1`, w.tenant.ID); err != nil {
		t.Fatal(err)
	}
	denver, _ := time.LoadLocation("America/Denver")
	at := time.Date(2026, 3, 31, 20, 0, 0, 0, denver)
	old := scheduleNow
	scheduleNow = func() time.Time { return at.Add(time.Minute) }
	t.Cleanup(func() { scheduleNow = old })
	w.fireAt(b, at.UTC())
	got := w.bindingTasks(b)
	if len(got) != 1 || got[0].Title != "Close out 2026-03-31" {
		t.Errorf("tasks = %+v, want the date in the zone the workspace has now", got)
	}
	if want := time.Date(2026, 4, 1, 20, 0, 0, 0, denver); !w.scheduleJob(b).NextRunAt.Equal(want) {
		t.Errorf("the next fire %v, want %v: worked out in the zone the workspace has now", w.scheduleJob(b).NextRunAt, want)
	}
}

func TestSchedule_DeletingTheAgentDeletesItsBindingsAndJobs(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, salesTax)
	id := w.scheduleJob(b).ID
	if _, err := w.svc.Delete(w.ctx, w.admin, a.Name); err != nil {
		t.Fatalf("deleting the agent: %v", err)
	}
	if got, _ := getBinding(w.ctx, w.pool, w.tenant.ID, b.ID); got != nil {
		t.Error("the agent's binding survived it")
	}
	if j, _ := models.GetJob(w.ctx, w.pool, w.tenant.ID, id); j != nil {
		t.Error("the agent's schedule job survived it")
	}
}

func TestSchedule_ListJobsShowsTheRowAsNotEditable(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, salesTax)
	id := w.scheduleJob(b).ID
	v, err := services.NewJobService(w.pool).Get(w.ctx, w.admin, id)
	if err != nil || v == nil {
		t.Fatalf("loading the job: %v", err)
	}
	if v.Editable {
		t.Error("a schedule trigger's job is listed as editable")
	}
}

func TestSchedule_SettingsValidatedOnBothSurfaces(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	for name, tc := range map[string]struct{ settings, want string }{
		"cron":        {`{"cron":"nope","title":"T {year}"}`, "valid 5-field cron"},
		"placeholder": {`{"cron":"0 8 2 * *","title":"T {fiscal}"}`, "unknown placeholder {fiscal}"},
		"no period":   {`{"cron":"0 8 2 * *","title":"T"}`, "period placeholder"},
	} {
		args := map[string]any{"kind": schedkind.KindName, "agent": a.Name, "role": roleMarketing, "settings": obj(t, tc.settings)}
		out, isErr := w.mcp(w.admin, toolCreateBinding, args)
		if !isErr || !strings.Contains(out, tc.want) {
			t.Errorf("%s over MCP: %q (error %v), want %q", name, out, isErr, tc.want)
		}
		if out, err := w.loopTool(w.admin, toolCreateBinding, args); err == nil || !strings.Contains(err.Error()+out, tc.want) {
			t.Errorf("%s in the agent loop: %q / %v, want %q", name, out, err, tc.want)
		}
	}
	if bs, _ := w.svc.ListBindings(w.ctx, w.admin, schedkind.KindName, ""); len(bs) != 0 {
		t.Errorf("%d bindings were saved despite the errors", len(bs))
	}
	// Both surfaces make a good one, and a bad edit leaves the job alone.
	out := w.mustMCP(w.admin, toolCreateBinding, map[string]any{
		"kind": schedkind.KindName, "agent": a.Name, "role": roleMarketing, "settings": obj(t, salesTax)})
	if !strings.Contains(out, schedkind.KindName) {
		t.Errorf("created: %s", out)
	}
	bs, _ := w.svc.ListBindings(w.ctx, w.admin, schedkind.KindName, "")
	if len(bs) != 1 {
		t.Fatalf("bindings = %d", len(bs))
	}
	if _, err := w.svc.UpdateBinding(w.ctx, w.admin, bs[0].ID, BindingInput{Settings: json.RawMessage(`{"cron":"x","title":"{year}"}`)}); err == nil {
		t.Error("a bad edit was accepted")
	}
	if j := w.scheduleJob(&bs[0].TriggerBinding); j.CronExpr != "0 8 2 * *" {
		t.Errorf("a refused edit changed the job: %q", j.CronExpr)
	}
}

func TestSchedule_TenantIsolationAndGenericJobTools(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, salesTax)
	other, err := models.UpsertTenant(w.ctx, w.pool, "T_other_"+uuid.NewString(), "other", "x",
		models.SanitizeSlug("other-"+uuid.NewString(), "T"), nil, nil)
	if err != nil {
		t.Fatalf("second tenant: %v", err)
	}
	t.Cleanup(func() { dropTenant(t, w.pool, other.ID) })

	if j, _ := models.GetTriggerScheduleJob(w.ctx, w.pool, other.ID, b.ID); j != nil {
		t.Error("another tenant can load the job")
	}
	jobs, _ := models.ClaimDueTasksForTenant(w.ctx, w.pool, other.ID, models.JobLaneFunction, 50)
	for _, j := range jobs {
		if j.Config != nil && strings.Contains(string(j.Config), b.ID.String()) {
			t.Error("another tenant claimed this tenant's schedule")
		}
	}
	w.fireAt(b, lastFire(t, w))
	var n int
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM app_tasks WHERE tenant_id = $1`, other.ID).Scan(&n)
	if n != 0 {
		t.Errorf("another tenant has %d tasks", n)
	}
	// The generic job tools leave the row to the binding.
	id := w.scheduleJob(b).ID
	jobSvc := services.NewJobService(w.pool)
	if err := jobSvc.Update(w.ctx, w.admin, id, services.UpdateInput{CronExpr: ptr("0 0 * * *")}); err == nil || !strings.Contains(err.Error(), "update_trigger_binding") {
		t.Errorf("update_job on a schedule trigger's job: %v", err)
	}
	if err := jobSvc.Delete(w.ctx, w.admin, id); err == nil {
		t.Error("delete_job removed a schedule trigger's job")
	}
	if j := w.scheduleJob(b); j.CronExpr != "0 8 2 * *" {
		t.Errorf("update_job changed the cron to %q", j.CronExpr)
	}
}

func TestSchedule_PeriodIsInTheTenantsTimezone(t *testing.T) {
	w := newWorld(t)
	if _, err := w.pool.Exec(w.ctx, `UPDATE tenants SET timezone = 'America/Denver' WHERE id = $1`, w.tenant.ID); err != nil {
		t.Fatal(err)
	}
	a := w.agent("Bookkeeper")
	b := w.bindSchedule(a.Name, `{"cron":"0 20 * * *","title":"Close out {date}","due_days":0}`)
	if j := w.scheduleJob(b); j.Timezone != "America/Denver" {
		t.Fatalf("job timezone %q", j.Timezone)
	}
	denver, _ := time.LoadLocation("America/Denver")
	// 20:00 on the 31st in Denver is already April 1st in UTC.
	at := time.Date(2026, 3, 31, 20, 0, 0, 0, denver)
	old := scheduleNow
	scheduleNow = func() time.Time { return at.Add(time.Minute) }
	t.Cleanup(func() { scheduleNow = old })
	w.fireAt(b, at.UTC())
	got := w.bindingTasks(b)
	if len(got) != 1 || got[0].Title != "Close out 2026-03-31" || got[0].Due.Format("2006-01-02") != "2026-03-31" {
		t.Errorf("tasks = %+v, want the day it is in Denver", got)
	}
}
