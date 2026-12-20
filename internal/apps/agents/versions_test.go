package agents

import (
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/services"
)

// versionCount is how many configuration versions an agent has.
func (w *world) versionCount(agentID uuid.UUID) int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*) FROM agent_config_versions WHERE tenant_id = $1 AND agent_user_id = $2`,
		w.tenant.ID, agentID).Scan(&n); err != nil {
		w.t.Fatalf("counting versions: %v", err)
	}
	return n
}

// wrote runs one edit and fails unless it added exactly one version.
func (w *world) wrote(agentID uuid.UUID, what string, edit func()) {
	w.t.Helper()
	before := w.versionCount(agentID)
	edit()
	if got := w.versionCount(agentID) - before; got != 1 {
		w.t.Errorf("%s wrote %d versions, want exactly 1", what, got)
	}
}

func (w *world) latest(agentID uuid.UUID) *ConfigVersion {
	w.t.Helper()
	v, err := latestVersion(w.ctx, w.pool, w.tenant.ID, agentID)
	if err != nil || v == nil {
		w.t.Fatalf("latest version: %v %v", v, err)
	}
	return v
}

// Every way to change an agent writes exactly one version: each tool over
// MCP and in Kit's own loop, the roles page, and a change that changes
// nothing writes none.
func TestVersions_EveryToolEditWritesExactlyOne(t *testing.T) {
	w := newWorld(t)
	d, err := w.svc.Create(w.ctx, w.admin, CreateInput{Name: "Promo Writer", Description: "Write promo copy."})
	if err != nil {
		t.Fatal(err)
	}
	id := d.UserID
	if n := w.versionCount(id); n != 1 {
		t.Fatalf("creating an agent wrote %d versions, want 1", n)
	}

	var schedID string
	mcpEdits := []struct {
		tool string
		args map[string]any
	}{
		{"update_agent", map[string]any{"agent": "Promo Writer", "description": "Write short promo copy.", "note": "too wordy"}},
		{"grant_agent_tool", map[string]any{"agent": "Promo Writer", "tool": "list_tasks"}},
		{"set_agent_roles", map[string]any{"agent": "Promo Writer", "roles": []any{roleMarketing, "kitchen"}}},
		{"revoke_agent_tool", map[string]any{"agent": "Promo Writer", "tool": "list_tasks"}},
		{toolScheduleAgent, map[string]any{"agent": "Promo Writer", "cron_expr": "0 9 * * 1", "instructions": "Plan the week."}},
	}
	for _, e := range mcpEdits {
		w.wrote(id, e.tool+" over MCP", func() { w.mustMCP(w.admin, e.tool, e.args) })
		if v := w.latest(id); v.Source != SourceMCP || v.ChangedBy == nil || *v.ChangedBy != w.admin.UserID {
			t.Errorf("%s: version source=%q by=%v, want mcp by the admin", e.tool, v.Source, v.ChangedBy)
		}
	}
	if v, err := getVersion(w.ctx, w.pool, w.tenant.ID, id, 2); err != nil || v.Note != "too wordy" || !strings.Contains(v.Summary, "charter") {
		t.Errorf("v2 = %+v (err %v), want the note and a summary naming the charter", v, err)
	}
	scheds, err := w.svc.ListSchedules(w.ctx, w.admin, id.String())
	if err != nil || len(scheds) != 1 {
		t.Fatalf("schedules: %v %v", scheds, err)
	}
	schedID = scheds[0].ID.String()
	for what, args := range map[string]map[string]any{
		"pausing a schedule":  {"schedule_id": schedID, "paused": true},
		"changing a schedule": {"schedule_id": schedID, "cron_expr": "0 10 * * 1"},
		"deleting a schedule": {"schedule_id": schedID, "delete": true},
	} {
		if what == "deleting a schedule" {
			continue // last, below
		}
		w.wrote(id, what, func() { w.mustMCP(w.admin, toolUpdateSchedule, args) })
	}
	w.wrote(id, "deleting a schedule", func() {
		w.mustMCP(w.admin, toolUpdateSchedule, map[string]any{"schedule_id": schedID, "delete": true})
	})

	// Kit's own loop.
	w.wrote(id, "update_agent in the loop", func() {
		if _, err := w.loopTool(w.admin, "update_agent", map[string]any{"agent": "Promo Writer", "max_turns_per_run": 7}); err != nil {
			t.Fatal(err)
		}
	})
	if v := w.latest(id); v.Source != SourceKit {
		t.Errorf("a loop edit recorded source %q, want kit", v.Source)
	}

	// The roles page and assign_role change an agent's roles too.
	w.wrote(id, "unassigning a role on the roles page", func() {
		if err := services.NewRoleService(w.pool).Unassign(w.ctx, w.admin, w.slackID(id), "kitchen"); err != nil {
			t.Fatal(err)
		}
	})

	// Saying the same thing again is not a change.
	before := w.versionCount(id)
	w.mustMCP(w.admin, "update_agent", map[string]any{"agent": "Promo Writer", "max_turns_per_run": float64(7)})
	w.mustMCP(w.admin, "set_agent_roles", map[string]any{"agent": "Promo Writer", "roles": []any{roleMarketing}})
	if got := w.versionCount(id); got != before {
		t.Errorf("edits that changed nothing wrote %d versions", got-before)
	}

	// A refused edit writes nothing.
	if out, isErr := w.mcp(w.admin, "update_agent", map[string]any{"agent": "Promo Writer", "model": "openai:gpt"}); !isErr {
		t.Errorf("a bad model was accepted: %s", out)
	}
	if got := w.versionCount(id); got != before {
		t.Errorf("a refused edit wrote %d versions", got-before)
	}

	history := w.mustMCP(w.admin, toolConfigHistory, map[string]any{"agent": "Promo Writer"})
	if !strings.Contains(history, "too wordy") || !strings.Contains(history, "Ada Admin") {
		t.Errorf("history should carry the note and who: %s", history)
	}
	one := w.mustMCP(w.admin, toolConfigHistory, map[string]any{"agent": "Promo Writer", "version": float64(2)})
	if !strings.Contains(one, "- Write promo copy.") || !strings.Contains(one, "+ Write short promo copy.") {
		t.Errorf("a version should show the charter as a line diff: %s", one)
	}
}

// A built-in is made in one step and has one version.
func TestVersions_ABuiltinStartsWithOne(t *testing.T) {
	w := newWorld(t)
	out := w.mustMCP(w.admin, toolAddBuiltin, map[string]any{"kind": "copywriter", "roles": []any{roleMarketing}})
	d, err := w.svc.Get(w.ctx, w.admin, "Copywriter")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if n := w.versionCount(d.UserID); n != 1 {
		t.Errorf("add_builtin_agent wrote %d versions, want 1", n)
	}
	if d.BuiltinKind != "copywriter" {
		t.Errorf("builtin kind = %q", d.BuiltinKind)
	}
	if v := w.latest(d.UserID); len(v.Config.Tools) == 0 || len(v.Config.Roles) != 1 {
		t.Errorf("the first version should hold the built-in's tools and role: %+v", v.Config)
	}
}

// Restoring a version reproduces the configuration it held, as one new
// version, and leaves the two switches that start work alone.
func TestVersions_RestoreReproducesTheEarlierConfig(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "list_tasks", "add_task_comment")
	id := a.UserID
	weekly, err := w.svc.CreateSchedule(w.ctx, w.admin, ScheduleInput{Agent: a.Name, Name: "Weekly", CronExpr: "0 9 * * 1", Instructions: "Plan the week."})
	if err != nil {
		t.Fatal(err)
	}
	good := w.latest(id)

	// Change everything.
	edits := []struct {
		tool string
		args map[string]any
	}{
		{"update_agent", map[string]any{"agent": a.Name, "name": "Promo Poet", "description": "Write sonnets.", "model": "anthropic:haiku",
			"max_turns_per_run": float64(3), "max_runs_per_task": float64(2), "daily_budget_usd": 0.5, "home_channel": "C0HOME"}},
		{"revoke_agent_tool", map[string]any{"agent": "Promo Poet", "tool": "list_tasks"}},
		{"grant_agent_tool", map[string]any{"agent": "Promo Poet", "tool": "get_task"}},
		{"set_agent_roles", map[string]any{"agent": "Promo Poet", "roles": []any{"kitchen"}}},
		{toolUpdateSchedule, map[string]any{"schedule_id": weekly.ID.String(), "delete": true}},
		{toolScheduleAgent, map[string]any{"agent": "Promo Poet", "cron_expr": "0 12 * * *", "instructions": "Write a poem."}},
		{"update_agent", map[string]any{"agent": "Promo Poet", "enabled": false}},
	}
	for _, e := range edits {
		w.mustMCP(w.admin, e.tool, e.args)
	}

	var out string
	w.wrote(id, "restore_agent_config", func() {
		out = w.mustMCP(w.admin, toolRestoreConfig, map[string]any{"agent": "Promo Poet", "version": float64(good.Version), "note": "the sonnets were a mistake"})
	})
	now := w.latest(id)
	if now.Source != SourceRestore || now.RestoredFrom == nil || *now.RestoredFrom != good.Version || now.Note != "the sonnets were a mistake" {
		t.Errorf("restore version = source %q from %v note %q", now.Source, now.RestoredFrom, now.Note)
	}

	// Everything a restore covers is back; schedule ids and the two
	// switches are not part of that.
	want, got := good.Config, now.Config
	if got.Enabled {
		t.Error("a restore switched the agent back on; it must leave enabled alone")
	}
	if !strings.Contains(out, "does not switch an agent on or off") || !strings.Contains(out, "paused") {
		t.Errorf("the restore should say what it left alone: %s", out)
	}
	if len(got.Schedules) != 1 || !got.Schedules[0].Paused {
		t.Fatalf("schedules after restore = %+v, want the weekly one, re-created paused", got.Schedules)
	}
	want.Enabled, got.Enabled = false, false
	for i := range want.Schedules {
		want.Schedules[i].ID, want.Schedules[i].Paused = "", false
	}
	for i := range got.Schedules {
		got.Schedules[i].ID, got.Schedules[i].Paused = "", false
	}
	if !reflect.DeepEqual(want, got) {
		t.Errorf("restored config differs from v%d:\nwant %+v\n got %+v", good.Version, want, got)
	}
	// And the live agent is what the version says.
	live, err := w.svc.Get(w.ctx, w.admin, "Promo Writer")
	if err != nil {
		t.Fatalf("the agent should have its old name back: %v", err)
	}
	if live.Description != "Write promo copy for events." || live.DefaultModel != DefaultModelRef ||
		!reflect.DeepEqual(live.Granted, []string{"add_task_comment", "list_tasks"}) || !reflect.DeepEqual(live.Roles, []string{roleMarketing}) {
		t.Errorf("live agent after restore: %+v", live)
	}

	// Restoring what is already there changes nothing.
	before := w.versionCount(id)
	if out := w.mustMCP(w.admin, toolRestoreConfig, map[string]any{"agent": a.Name, "version": float64(good.Version)}); !strings.Contains(out, "already matches") {
		t.Errorf("a no-op restore: %s", out)
	}
	if w.versionCount(id) != before {
		t.Error("a no-op restore wrote a version")
	}
	if out, isErr := w.mcp(w.admin, toolRestoreConfig, map[string]any{"agent": a.Name, "version": float64(99)}); !isErr {
		t.Errorf("restoring a version that does not exist: %s", out)
	}
}

// A restore is an edit: a version that can't be applied as it stands is
// refused whole.
func TestVersions_RestoreIsCheckedLikeAnEdit(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer", "list_tasks")
	good := w.latest(a.UserID)
	w.mustMCP(w.admin, "update_agent", map[string]any{"agent": a.Name, "description": "Something else."})
	// The role the old version names is gone.
	if _, err := w.pool.Exec(w.ctx, `DELETE FROM roles WHERE tenant_id = $1 AND name = $2`, w.tenant.ID, roleMarketing); err != nil {
		t.Fatal(err)
	}
	before := w.versionCount(a.UserID)
	out, isErr := w.mcp(w.admin, toolRestoreConfig, map[string]any{"agent": a.Name, "version": float64(good.Version)})
	if !isErr || !strings.Contains(out, "can't be restored") {
		t.Errorf("restore with a missing role: isErr=%v %s", isErr, out)
	}
	if live, _ := w.svc.Get(w.ctx, w.admin, a.Name); live == nil || live.Description != "Something else." {
		t.Errorf("a refused restore changed the agent: %+v", live)
	}
	if w.versionCount(a.UserID) != before {
		t.Error("a refused restore wrote a version")
	}
	if out, isErr := w.mcp(w.maya, toolRestoreConfig, map[string]any{"agent": a.Name, "version": float64(1)}); !isErr || !strings.Contains(out, "Only admins") {
		t.Errorf("a member restored a version: %s", out)
	}
}
