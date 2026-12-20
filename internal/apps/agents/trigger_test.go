package agents

// Code triggers and the run's subject: an app's sync opens a deduped task
// for an agent, and nothing but Kit's own code can say who a run is about.

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/services"
)

func (w *world) open(in task.AgentTask) task.AgentTaskResult {
	w.t.Helper()
	in.TenantID, in.App = w.tenant.ID, "events"
	res, err := task.Service().OpenForAgent(w.ctx, in)
	if err != nil {
		w.t.Fatalf("OpenForAgent: %v", err)
	}
	return res
}

func TestCodeTrigger_OpensOneDedupedTaskAndQueuesARun(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Copywriter")
	in := task.AgentTask{
		AgentUserID: a.UserID, RoleName: roleMarketing, Title: "Draft the trivia post",
		DedupKey: "promo:" + uuid.NewString() + ":instagram:week_before",
	}
	res := w.open(in)
	if res.Task == nil || res.Existed || res.Skipped != "" {
		t.Fatalf("first open: %+v", res)
	}
	if res.Task.AssigneeUserID == nil || *res.Task.AssigneeUserID != a.UserID {
		t.Error("the task should be assigned to the agent")
	}
	run := w.onlyRun()
	if run.Trigger != TriggerCode || run.RequestedBy != nil || run.Status != StatusQueued {
		t.Errorf("run = %q requested by %v status %q, want a queued code run nobody asked for", run.Trigger, run.RequestedBy, run.Status)
	}
	_, events := w.taskNow(res.Task.ID)
	if len(events) == 0 || events[0].AuthorID != nil || !strings.Contains(events[0].Content, "events app") {
		t.Errorf("the log should say Kit opened it for the app, by nobody: %+v", events)
	}

	// The next sync changes nothing, and neither does one after the task
	// is closed: the key matches across every status.
	if again := w.open(in); !again.Existed || again.Task.ID != res.Task.ID {
		t.Errorf("second open: %+v, want the same task reported as existing", again)
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Drafted.", "outcome": OutcomeDone}))
	w.runDue()
	if again := w.open(in); !again.Existed {
		t.Error("a closed task's key should still match")
	}
	if n := len(w.runs()); n != 1 {
		t.Errorf("runs = %d, want 1", n)
	}
}

func TestCodeTrigger_SkipsCleanlyWhenTheAgentCannotTakeIt(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Copywriter")
	base := task.AgentTask{AgentUserID: a.UserID, RoleName: roleMarketing, Title: "Draft"}
	key := func() string { return "promo:" + uuid.NewString() }

	cases := map[string]func() task.AgentTask{
		"no such agent": func() task.AgentTask { in := base; in.AgentUserID = uuid.New(); return in },
		"a person is not an agent": func() task.AgentTask {
			in := base
			in.AgentUserID = w.maya.UserID
			return in
		},
		"a role it was not given": func() task.AgentTask { in := base; in.RoleName = "kitchen"; return in },
		"the member role":         func() task.AgentTask { in := base; in.RoleName = "member"; return in },
		"no such role":            func() task.AgentTask { in := base; in.RoleName = "nonesuch"; return in },
	}
	for name, mk := range cases {
		in := mk()
		in.DedupKey = key()
		if res := w.open(in); res.Skipped == "" || res.Task != nil {
			t.Errorf("%s: %+v, want skipped with no task", name, res)
		}
	}
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disabling: %v", err)
	}
	in := base
	in.DedupKey = key()
	if res := w.open(in); !strings.Contains(res.Skipped, "disabled") || res.Task != nil {
		t.Errorf("disabled agent: %+v, want skipped", res)
	}
	if n := len(w.runs()); n != 0 {
		t.Errorf("runs = %d, want none", n)
	}
	var tasks int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*) FROM app_tasks WHERE tenant_id = $1`, w.tenant.ID).Scan(&tasks); err != nil || tasks != 0 {
		t.Errorf("tasks = %d (err %v), want none written", tasks, err)
	}
	if _, err := task.Service().OpenForAgent(w.ctx, task.AgentTask{TenantID: w.tenant.ID, AgentUserID: a.UserID, RoleName: roleMarketing, Title: "x"}); err == nil {
		t.Error("a code trigger with no dedup key should be an error")
	}
}

// subjectWords are the argument names a caller might try.
var subjectWords = []string{"on_behalf_of", "subject", "subject_user_id", "onBehalfOf", "OnBehalfOf"}

func TestSubject_NoToolSurfaceCanSetIt(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")

	// No input type a tool decodes into has anywhere to put one.
	for _, typ := range []reflect.Type{reflect.TypeFor[task.CreateInput](), reflect.TypeFor[task.UpdateInput]()} {
		for i := range typ.NumField() {
			if n := strings.ToLower(typ.Field(i).Name); strings.Contains(n, "behalf") || strings.Contains(n, "subject") {
				t.Errorf("%s has field %s: a tool handler could fill it", typ.Name(), typ.Field(i).Name)
			}
		}
	}
	// No tool on either surface declares one.
	metas := append([]services.ToolMeta{}, services.JobTools...)
	metas = append(metas, services.MemoryTools...)
	for _, app := range apps.All() {
		metas = append(metas, app.ToolMetas()...)
	}
	for _, m := range metas {
		raw, _ := json.Marshal(m.Schema)
		for _, word := range subjectWords {
			if word == "subject" {
				continue // send_email's subject line
			}
			if strings.Contains(string(raw), `"`+word+`"`) {
				t.Errorf("tool %s declares %s", m.Name, word)
			}
		}
	}

	// And passing one anyway does nothing, on both surfaces.
	args := func(title string) map[string]any {
		out := map[string]any{"title": title, "role_scope": roleMarketing, "assignee": a.Name}
		for _, word := range subjectWords {
			out[word] = w.omar.UserID.String()
		}
		return out
	}
	if out, isErr := w.appMCP("task", w.maya, "create_task", args("Via MCP")); isErr {
		t.Fatalf("mcp create_task: %s", out)
	}
	// Kit's own loop refuses arguments a tool does not declare.
	if out, err := w.loopTool(w.maya, "create_task", args("Via the loop")); err != nil || !strings.Contains(out, "Unknown argument") {
		t.Fatalf("loop create_task with a subject: %q, %v; want the unknown arguments refused", out, err)
	}
	handoff := map[string]any{"agent": a.Name, "tasks": []any{args("Via handoff")}}
	for _, word := range subjectWords {
		handoff[word] = w.omar.UserID.String()
	}
	w.mustMCP(w.maya, toolHandoff, handoff)

	rows, err := w.pool.Query(w.ctx, `SELECT id, title, on_behalf_of FROM app_tasks WHERE tenant_id = $1`, w.tenant.ID)
	if err != nil {
		t.Fatalf("listing tasks: %v", err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var title string
		var subject *uuid.UUID
		if err := rows.Scan(&id, &title, &subject); err != nil {
			t.Fatalf("scanning: %v", err)
		}
		if subject != nil {
			t.Errorf("task %q got a subject from a tool call", title)
		}
		ids = append(ids, id)
	}
	if len(ids) != 2 {
		t.Fatalf("tasks = %d, want 2 (MCP and handoff; the loop refused its call)", len(ids))
	}
	// update_task can't add one afterwards either.
	upd := map[string]any{"task_id": ids[0].String(), "title": "Renamed"}
	for _, word := range subjectWords {
		upd[word] = w.omar.UserID.String()
	}
	if out, isErr := w.appMCP("task", w.maya, "update_task", upd); isErr {
		t.Fatalf("mcp update_task: %s", out)
	}
	if out, err := w.loopTool(w.maya, "update_task", upd); err != nil || !strings.Contains(out, "Unknown argument") {
		t.Fatalf("loop update_task with a subject: %q, %v; want refused", out, err)
	}
	var withSubject int
	if err := w.pool.QueryRow(w.ctx,
		`SELECT (SELECT count(*) FROM app_tasks WHERE tenant_id = $1 AND on_behalf_of IS NOT NULL)
		      + (SELECT count(*) FROM agent_runs WHERE tenant_id = $1 AND on_behalf_of IS NOT NULL)`,
		w.tenant.ID).Scan(&withSubject); err != nil || withSubject != 0 {
		t.Errorf("tasks and runs with a subject = %d (err %v), want 0", withSubject, err)
	}
	if n := len(w.runs()); n != 2 {
		t.Errorf("runs = %d, want one per task", n)
	}

	// Code can: that is the one way in.
	res := w.open(task.AgentTask{
		AgentUserID: a.UserID, RoleName: roleMarketing, Title: "About Omar",
		DedupKey: "test:" + uuid.NewString(), Subject: &w.omar.UserID,
	})
	runs := w.runs()
	last := runs[len(runs)-1]
	if res.Task == nil || last.OnBehalfOf == nil || *last.OnBehalfOf != w.omar.UserID {
		t.Errorf("a code trigger with a subject should carry it to the run: %+v", last)
	}
}

func TestRuns_ASubjectsTranscriptOpensOnlyForThem(t *testing.T) {
	w := newWorld(t)
	noStartDelay(t)
	a := w.agent("Helper")
	w.people("test_people", w.omar)
	s := w.schedule(a.Name, "Look after each person.", "test_people")
	w.llm.script(
		callTool("get_memory", map[string]any{"name": "SECRET-IN-TRANSCRIPT"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "SUMMARY-FOR-OMAR", "outcome": OutcomeDone}),
	)
	w.fire(s)
	run := w.onlyRun()
	args := map[string]any{"run_id": run.ID.String()}

	check := func(surface string, get func(c *services.Caller) (string, bool)) {
		admin, isErr := get(w.admin)
		if isErr || strings.Contains(admin, "SUMMARY-FOR-OMAR") || !strings.Contains(admin, "Cost: $") ||
			!strings.Contains(admin, "Status: completed") {
			t.Errorf("%s: an admin should see status and cost, and not the summary: %s", surface, admin)
		}
		if strings.Contains(admin, "SECRET-IN-TRANSCRIPT") || !strings.Contains(admin, "withheld") {
			t.Errorf("%s: an admin must not see the transcript of a run about Omar: %s", surface, admin)
		}
		own, isErr := get(w.omar)
		if isErr || !strings.Contains(own, "SECRET-IN-TRANSCRIPT") {
			t.Errorf("%s: the subject should see their own run's transcript: %s", surface, own)
		}
		if out, isErr := get(w.maya); !isErr || strings.Contains(out, "SUMMARY-FOR-OMAR") {
			t.Errorf("%s: someone else should not find the run: %s", surface, out)
		}
	}
	check("mcp", func(c *services.Caller) (string, bool) { return w.mcp(c, "get_agent_run", args) })
	check("loop", func(c *services.Caller) (string, bool) {
		out, err := w.loopTool(c, "get_agent_run", args)
		if err != nil {
			return err.Error(), true
		}
		return out, false
	})
	if out := w.mustMCP(w.omar, "list_agent_runs", map[string]any{}); !strings.Contains(out, run.ID.String()) {
		t.Errorf("Omar should see the run about him listed: %s", out)
	}
	if out := w.mustMCP(w.maya, "list_agent_runs", map[string]any{}); strings.Contains(out, run.ID.String()) {
		t.Errorf("Maya should not see a run about Omar: %s", out)
	}
}
