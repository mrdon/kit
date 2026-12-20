package agents

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/services"
)

// consoleAPI serves the agents console routes through the real session,
// tenant and CSRF chain, so a cookie is judged exactly as in production.
type consoleAPI struct {
	w      *world
	mux    *http.ServeMux
	signer *auth.SessionSigner
}

func (w *world) console() *consoleAPI {
	w.t.Helper()
	signer, err := auth.NewSessionSigner("agents-test-secret-with-plenty-of-entropy")
	if err != nil {
		w.t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerConsoleRoutes(mux, &AgentsApp{pool: w.pool, svc: w.svc, signer: signer})
	return &consoleAPI{w: w, mux: mux, signer: signer}
}

func (a *consoleAPI) cookie(c *services.Caller) *http.Cookie {
	a.w.t.Helper()
	rec := httptest.NewRecorder()
	if err := a.signer.Issue(a.w.ctx, rec, a.w.pool, c.TenantID, c.UserID, "/"); err != nil {
		a.w.t.Fatal(err)
	}
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == auth.SessionCookieName && ck.Value != "" {
			return ck
		}
	}
	a.w.t.Fatal("no session cookie")
	return nil
}

// call makes one request as a person. into, when not nil, receives the
// decoded body of a 200.
func (a *consoleAPI) call(c *services.Caller, method, path string, body, into any) (int, string) {
	a.w.t.Helper()
	return a.callOn(a.w.tenant.Slug, c, method, path, body, into)
}

func (a *consoleAPI) callOn(slug string, c *services.Caller, method, path string, body, into any) (int, string) {
	a.w.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "/"+slug+"/api/"+path, bytes.NewReader(raw))
	req.Header.Set(console.CSRFHeader, "1")
	if c != nil {
		req.AddCookie(a.cookie(c))
	}
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	if into != nil && rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			a.w.t.Fatalf("%s %s: decoding %s: %v", method, path, rec.Body, err)
		}
	}
	return rec.Code, rec.Body.String()
}

func (a *consoleAPI) ok(c *services.Caller, method, path string, body, into any) {
	a.w.t.Helper()
	if code, out := a.call(c, method, path, body, into); code != http.StatusOK {
		a.w.t.Fatalf("%s %s = %d %s", method, path, code, out)
	}
}

// An admin creates, edits, disables and schedules an agent from the
// console, and sees its runs, spend and versions. Each console save is
// one version, marked as from the console.
func TestConsole_AnAdminManagesAnAgentEndToEnd(t *testing.T) {
	w := newWorld(t)
	api := w.console()

	var meta metaJSON
	api.ok(w.admin, http.MethodGet, "agents/meta", nil, &meta)
	effects := map[string]string{}
	for _, tool := range meta.Tools {
		effects[tool.Name] = tool.Effect
	}
	if effects["post_to_channel"] != string(services.EffectExternal) || effects["list_tasks"] != string(services.EffectRead) {
		t.Errorf("meta should class the grantable tools by effect: %v", effects)
	}
	if len(meta.Roles) == 0 || len(meta.Builtins) == 0 || len(meta.Models) == 0 {
		t.Errorf("meta is missing choices: %+v", meta)
	}

	var made agentDetailJSON
	api.ok(w.admin, http.MethodPost, "agents", map[string]any{
		"name": "Promo Writer", "charter": "Write promo copy.", "model": "anthropic:sonnet",
		"roles": []string{roleMarketing}, "tools": []string{"list_tasks", "post_to_channel"}, "daily_budget_usd": 2.5,
	}, &made)
	id, _ := uuid.Parse(made.ID)
	if made.Name != "Promo Writer" || len(made.Roles) != 1 || len(made.Tools) != 2 || made.Version != 1 || !made.Enabled {
		t.Fatalf("created agent: %+v", made)
	}
	if made.Tools[1].Name != "post_to_channel" || made.Tools[1].Effect != string(services.EffectExternal) {
		t.Errorf("a granted tool should carry its effect class: %+v", made.Tools)
	}
	if n := w.versionCount(id); n != 1 {
		t.Errorf("a console create wrote %d versions, want 1", n)
	}
	if v := w.latest(id); v.Source != SourceConsole {
		t.Errorf("a console create recorded source %q", v.Source)
	}

	// One save changing charter, limits, roles and tools at once.
	var edited agentDetailJSON
	w.wrote(id, "a console save", func() {
		api.ok(w.admin, http.MethodPatch, "agents/"+made.ID, map[string]any{
			"charter": "Write short promo copy.", "max_turns_per_run": 9,
			"roles": []string{roleMarketing, "kitchen"}, "tools": []string{"list_tasks"}, "note": "tighten it",
		}, &edited)
	})
	if edited.Charter != "Write short promo copy." || edited.MaxTurnsPerRun != 9 || len(edited.Roles) != 2 || len(edited.Tools) != 1 || edited.Version != 2 {
		t.Errorf("edited agent: %+v", edited)
	}
	if v := w.latest(id); v.Source != SourceConsole || v.Note != "tighten it" {
		t.Errorf("console save version: source %q note %q", v.Source, v.Note)
	}
	// A refused save changes nothing, whichever part is wrong.
	before := w.versionCount(id)
	for _, bad := range []map[string]any{
		{"charter": "x", "tools": []string{"no_such_tool"}},
		{"charter": "x", "roles": []string{"no_such_role"}},
		{"charter": "x", "model": "openai:gpt"},
	} {
		if code, out := api.call(w.admin, http.MethodPatch, "agents/"+made.ID, bad, nil); code != http.StatusBadRequest {
			t.Errorf("save %v = %d %s, want 400", bad, code, out)
		}
	}
	if d, _ := w.svc.Get(w.ctx, w.admin, made.ID); d.Description != "Write short promo copy." || w.versionCount(id) != before {
		t.Errorf("a refused save changed the agent or its history: %+v", d)
	}

	// Disable, then enable.
	w.wrote(id, "disabling", func() {
		api.ok(w.admin, http.MethodPatch, "agents/"+made.ID, map[string]any{"enabled": false}, &edited)
	})
	if edited.Enabled {
		t.Error("the agent should be disabled")
	}
	api.ok(w.admin, http.MethodPatch, "agents/"+made.ID, map[string]any{"enabled": true}, &edited)

	// Schedule, pause, delete.
	var sched scheduleJSON
	w.wrote(id, "scheduling", func() {
		api.ok(w.admin, http.MethodPost, "agents/"+made.ID+"/schedules",
			map[string]any{"name": "Weekly", "cron_expr": "0 9 * * 1", "instructions": "Plan the week."}, &sched)
	})
	w.wrote(id, "pausing a schedule", func() {
		api.ok(w.admin, http.MethodPatch, "agent-schedules/"+sched.ID, map[string]any{"paused": true}, &sched)
	})
	if !sched.Paused || sched.NextRunAt != nil {
		t.Errorf("paused schedule: %+v", sched)
	}
	if code, out := api.call(w.admin, http.MethodPost, "agents/"+made.ID+"/schedules",
		map[string]any{"cron_expr": "not a cron", "instructions": "x"}, nil); code != http.StatusBadRequest {
		t.Errorf("a bad cron = %d %s", code, out)
	}
	api.ok(w.admin, http.MethodGet, "agents/"+made.ID, nil, &edited)
	if len(edited.Schedules) != 1 || edited.Schedules[0].Name != "Weekly" {
		t.Errorf("detail schedules: %+v", edited.Schedules)
	}

	// A run, then what the console shows of it.
	tk := w.assign("Write a post for trivia night", id)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Drafted the post.", "outcome": OutcomeDone}))
	w.runDue()
	var runs []runJSON
	api.ok(w.admin, http.MethodGet, "agent-runs?agent="+made.ID, nil, &runs)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	r := runs[0]
	if r.Status != StatusCompleted || r.Trigger == "" || r.Summary != "Drafted the post." || r.KeySource != "global" ||
		r.DurationMS == nil || r.TokensIn == 0 || r.Version != w.latest(id).Version || r.TaskID != tk.ID.String() || r.Subject != "" {
		t.Errorf("run row: %+v", r)
	}
	var byTask []runJSON
	api.ok(w.admin, http.MethodGet, "agent-runs?task="+tk.ID.String(), nil, &byTask)
	if len(byTask) != 1 || byTask[0].ID != r.ID {
		t.Errorf("runs by task: %+v", byTask)
	}
	var detail runDetailJSON
	api.ok(w.admin, http.MethodGet, "agent-runs/"+r.ID, nil, &detail)
	if !strings.Contains(detail.Transcript, toolFinishTaskRun) || detail.TranscriptWithheld || len(detail.Signals) == 0 {
		t.Errorf("run detail: %+v", detail)
	}

	var spend struct {
		DailyBudgetUSD float64 `json:"daily_budget_usd"`
		TodayUSD       float64 `json:"today_usd"`
		Days           []struct {
			Day     string  `json:"day"`
			CostUSD float64 `json:"cost_usd"`
			Runs    int     `json:"runs"`
		} `json:"days"`
	}
	api.ok(w.admin, http.MethodGet, "agents/"+made.ID+"/spend?days=7", nil, &spend)
	if spend.DailyBudgetUSD != 2.5 || len(spend.Days) != 7 || spend.TodayUSD <= 0 ||
		spend.Days[6].Runs != 1 || spend.Days[6].CostUSD != spend.TodayUSD || spend.Days[0].Runs != 0 {
		t.Errorf("spend: %+v", spend)
	}

	// Versions, a diff, and a restore from the console.
	var versions []versionJSON
	api.ok(w.admin, http.MethodGet, "agents/"+made.ID+"/versions", nil, &versions)
	if len(versions) != w.versionCount(id) || versions[len(versions)-1].Version != 1 || versions[0].By != "Ada Admin" {
		t.Errorf("versions: %+v", versions)
	}
	var v2 versionDetailJSON
	api.ok(w.admin, http.MethodGet, "agents/"+made.ID+"/versions/2", nil, &v2)
	fields := map[string]bool{}
	for _, ch := range v2.Changes {
		fields[ch.Field] = true
		if ch.Field == "charter" && len(ch.Lines) == 0 {
			t.Error("the charter change should come with a line diff")
		}
	}
	if !fields["charter"] || !fields["tools"] || !fields["roles"] || !fields["max_turns_per_run"] {
		t.Errorf("v2 changes: %+v", v2.Changes)
	}
	var restored struct {
		Version int      `json:"version"`
		Notes   []string `json:"notes"`
	}
	w.wrote(id, "a console restore", func() {
		api.ok(w.admin, http.MethodPost, "agents/"+made.ID+"/versions/1/restore", map[string]any{"note": "back to the start"}, &restored)
	})
	if d, _ := w.svc.Get(w.ctx, w.admin, made.ID); d.Description != "Write promo copy." || len(d.Granted) != 2 || restored.Version == 0 {
		t.Errorf("after restoring v1: %+v (%+v)", d, restored)
	}

	var signals struct {
		Report services.AgentSignalReport `json:"report"`
	}
	api.ok(w.admin, http.MethodGet, "agents/"+made.ID+"/signals", nil, &signals)
	if signals.Report.Runs != 1 || signals.Report.Signals[services.SignalRunCompleted] != 1 {
		t.Errorf("signals: %+v", signals.Report)
	}

	var list []agentDetailJSON
	api.ok(w.admin, http.MethodGet, "agents", nil, &list)
	if len(list) != 1 || list[0].SpentToday != spend.TodayUSD {
		t.Errorf("list: %+v", list)
	}
	api.ok(w.admin, http.MethodDelete, "agents/"+made.ID, nil, nil)
	api.ok(w.admin, http.MethodGet, "agents", nil, &list)
	if len(list) != 0 {
		t.Errorf("a deleted agent is still listed: %+v", list)
	}
}

// adminRoutes is every admin route of the console API, with the id of an
// agent, a schedule and a version filled in by the caller.
func adminRoutes(agentID, scheduleID string) []struct{ method, path string } {
	return []struct{ method, path string }{
		{http.MethodGet, "agents"},
		{http.MethodPost, "agents"},
		{http.MethodGet, "agents/meta"},
		{http.MethodPost, "agents/builtin"},
		{http.MethodGet, "agents/" + agentID},
		{http.MethodPatch, "agents/" + agentID},
		{http.MethodDelete, "agents/" + agentID},
		{http.MethodPost, "agents/" + agentID + "/builtin-switch"},
		{http.MethodPost, "agents/" + agentID + "/schedules"},
		{http.MethodPatch, "agent-schedules/" + scheduleID},
		{http.MethodDelete, "agent-schedules/" + scheduleID},
		{http.MethodGet, "agents/" + agentID + "/spend"},
		{http.MethodGet, "agents/" + agentID + "/signals"},
		{http.MethodGet, "agents/" + agentID + "/review"},
		{http.MethodGet, "agents/" + agentID + "/versions"},
		{http.MethodGet, "agents/" + agentID + "/versions/1"},
		{http.MethodPost, "agents/" + agentID + "/versions/1/restore"},
	}
}

// A non-admin reaches none of the admin API, a signed-out request none of
// it at all, and a state-changing request without the CSRF header is
// refused. Nothing changes.
func TestConsole_NonAdminsReachNothing(t *testing.T) {
	w := newWorld(t)
	api := w.console()
	a := w.agent("Promo Writer", "list_tasks")
	s := w.schedule(a.Name, "Plan the week.", "")
	versions := w.versionCount(a.UserID)
	body := map[string]any{"name": "Sneaky", "charter": "pwned", "enabled": false, "paused": true, "kind": "copywriter",
		"cron_expr": "0 9 * * *", "instructions": "x", "roles": []string{}, "tools": []string{}}

	for _, rt := range adminRoutes(a.UserID.String(), s.ID.String()) {
		if code, out := api.call(w.maya, rt.method, rt.path, body, nil); code != http.StatusForbidden {
			t.Errorf("%s %s as a member = %d %s, want 403", rt.method, rt.path, code, out)
		}
		if code, out := api.call(nil, rt.method, rt.path, body, nil); code != http.StatusUnauthorized {
			t.Errorf("%s %s signed out = %d %s, want 401", rt.method, rt.path, code, out)
		}
	}
	for _, path := range []string{"agent-runs", "agent-runs/" + uuid.NewString()} {
		if code, _ := api.call(nil, http.MethodGet, path, nil, nil); code != http.StatusUnauthorized {
			t.Errorf("GET %s signed out = %d, want 401", path, code)
		}
	}
	// An admin without the CSRF header.
	req := httptest.NewRequest(http.MethodDelete, "/"+w.tenant.Slug+"/api/agents/"+a.UserID.String(), nil)
	req.AddCookie(api.cookie(w.admin))
	rec := httptest.NewRecorder()
	api.mux.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Errorf("a delete without the CSRF header went through: %d", rec.Code)
	}

	d, err := w.svc.Get(w.ctx, w.admin, a.Name)
	if err != nil || d.Description != a.Description || !d.Enabled || w.versionCount(a.UserID) != versions {
		t.Errorf("a refused request changed the agent: %+v (%v)", d, err)
	}
	if list, _ := w.svc.List(w.ctx, w.admin); len(list) != 1 {
		t.Errorf("a refused request made an agent: %d agents", len(list))
	}
	// A member's run list is theirs alone: empty here, and a run about
	// nobody is not found.
	tk := w.assign("Write a post", a.UserID)
	_ = tk
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}))
	w.runDue()
	var runs []runJSON
	api.ok(w.maya, http.MethodGet, "agent-runs", nil, &runs)
	if len(runs) != 0 {
		t.Errorf("a member sees runs that were not about them: %+v", runs)
	}
	if code, out := api.call(w.maya, http.MethodGet, "agent-runs/"+w.onlyRun().ID.String(), nil, nil); code != http.StatusNotFound {
		t.Errorf("a member opened a run about nobody: %d %s", code, out)
	}
}

// Another tenant's ids are not found on every route, for that tenant's
// own admin, and its session does not open this tenant's API.
func TestConsole_AnotherTenantsIdsAreNotFound(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "list_tasks")
	s := w.schedule(a.Name, "Plan the week.", "")
	w.assign("Write a post", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}))
	w.runDue()
	run := w.onlyRun()
	versions := w.versionCount(a.UserID)

	other := newWorld(t)
	api := other.console()
	body := map[string]any{"charter": "pwned", "paused": true, "on": true, "cron_expr": "0 9 * * *", "instructions": "x"}
	for _, rt := range adminRoutes(a.UserID.String(), s.ID.String()) {
		if !strings.Contains(rt.path, a.UserID.String()) && !strings.Contains(rt.path, s.ID.String()) {
			continue // routes that name no id
		}
		if code, out := api.call(other.admin, rt.method, rt.path, body, nil); code != http.StatusNotFound {
			t.Errorf("%s %s with another tenant's id = %d %s, want 404", rt.method, rt.path, code, out)
		}
	}
	if code, out := api.call(other.admin, http.MethodGet, "agent-runs/"+run.ID.String(), nil, nil); code != http.StatusNotFound {
		t.Errorf("another tenant's run = %d %s, want 404", code, out)
	}
	if code, out := api.call(other.admin, http.MethodGet, "agent-runs?agent="+a.UserID.String(), nil, nil); code != http.StatusNotFound {
		t.Errorf("runs of another tenant's agent = %d %s, want 404", code, out)
	}
	var runs []runJSON
	api.ok(other.admin, http.MethodGet, "agent-runs?task="+run.TaskID.String(), nil, &runs)
	if len(runs) != 0 {
		t.Errorf("runs on another tenant's task: %+v", runs)
	}
	// The other tenant's admin session on this tenant's path.
	if code, _ := api.callOn(w.tenant.Slug, other.admin, http.MethodGet, "agents", nil, nil); code == http.StatusOK {
		t.Error("another tenant's session listed this tenant's agents")
	}

	d, err := w.svc.Get(w.ctx, w.admin, a.Name)
	if err != nil || d.Description != a.Description || w.versionCount(a.UserID) != versions {
		t.Errorf("another tenant changed the agent: %+v (%v)", d, err)
	}
	if got := w.job(s.ID); got == nil || got.Status != "active" {
		t.Errorf("another tenant changed the schedule: %+v", got)
	}
}
