package agents

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// A run about one person: the console API gives an admin its status, cost
// and tokens, and neither transcript nor summary; the person gets both;
// anyone else gets nothing.
func TestConsole_ASubjectRunsTranscriptIsTheirsAlone(t *testing.T) {
	w := newWorld(t)
	api := w.console()
	noStartDelay(t)
	a := w.agent("Helper")
	w.people("test_people", w.omar)
	s := w.schedule(a.Name, "Look after each person.", "test_people")
	w.llm.script(
		callTool("get_memory", map[string]any{"name": "SECRET-IN-TRANSCRIPT"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "SUMMARY-ABOUT-OMAR", "outcome": OutcomeDone}),
	)
	w.fire(s)
	run := w.onlyRun()

	code, raw := api.call(w.admin, http.MethodGet, "agent-runs/"+run.ID.String(), nil, nil)
	var admin runDetailJSON
	_ = json.Unmarshal([]byte(raw), &admin)
	if code != http.StatusOK || strings.Contains(raw, "SECRET-IN-TRANSCRIPT") || strings.Contains(raw, "SUMMARY-ABOUT-OMAR") {
		t.Fatalf("an admin's view of a run about Omar leaks: %d %s", code, raw)
	}
	if !admin.TranscriptWithheld || !admin.SummaryWithheld || admin.Transcript != "" || admin.Summary != "" ||
		admin.Subject != "Omar Outsider" || admin.AboutMe || admin.Status != StatusCompleted || admin.CostUSD <= 0 || admin.TokensIn == 0 {
		t.Errorf("an admin should see status, cost and tokens, with the rest marked withheld: %+v", admin)
	}
	if _, raw := api.call(w.admin, http.MethodGet, "agent-runs?agent="+a.UserID.String(), nil, nil); strings.Contains(raw, "SUMMARY-ABOUT-OMAR") || !strings.Contains(raw, "Omar Outsider") {
		t.Errorf("the admin's run list should name the subject and not carry the summary: %s", raw)
	}

	var own runDetailJSON
	api.ok(w.omar, http.MethodGet, "agent-runs/"+run.ID.String(), nil, &own)
	if !strings.Contains(own.Transcript, "SECRET-IN-TRANSCRIPT") || own.Summary != "SUMMARY-ABOUT-OMAR" || own.TranscriptWithheld || !own.AboutMe {
		t.Errorf("Omar should see his own run in full: %+v", own)
	}
	if strings.Contains(own.Transcript, "signature") {
		t.Errorf("the transcript should come through the shared formatter: %s", own.Transcript)
	}
	var mine []runJSON
	api.ok(w.omar, http.MethodGet, "agent-runs", nil, &mine)
	if len(mine) != 1 || mine[0].Summary != "SUMMARY-ABOUT-OMAR" {
		t.Errorf("Omar's run list: %+v", mine)
	}
	if len(own.Signals) != 0 {
		t.Errorf("signals are for admins: %+v", own.Signals)
	}

	if code, raw := api.call(w.maya, http.MethodGet, "agent-runs/"+run.ID.String(), nil, nil); code != http.StatusNotFound || strings.Contains(raw, "OMAR") {
		t.Errorf("Maya opened a run about Omar: %d %s", code, raw)
	}
	// The signals an admin reviews with say nothing of the run's content.
	if _, raw := api.call(w.admin, http.MethodGet, "agents/"+a.UserID.String()+"/signals", nil, nil); strings.Contains(raw, "SUMMARY-ABOUT-OMAR") || strings.Contains(raw, "SECRET") {
		t.Errorf("signals leak a subject run: %s", raw)
	}
}

// The built-in switches: the console shows whether each built-in's work
// is on and what the path it replaces is doing, and flips it through the
// same code as the tools.
func TestConsole_BuiltinSwitches(t *testing.T) {
	w := newWorld(t)
	api := w.console()

	var copy agentDetailJSON
	api.ok(w.admin, http.MethodPost, "agents/builtin", map[string]any{"kind": "copywriter", "roles": []string{roleMarketing}}, &copy)
	if copy.Builtin == nil || copy.Builtin.Kind != "copywriter" || copy.Builtin.On || !copy.Builtin.NeedsRole || !copy.Builtin.CanSwitch ||
		!strings.Contains(copy.Builtin.Legacy, "by hand") {
		t.Fatalf("a new Copywriter should be off with the promo list worked by hand: %+v", copy.Builtin)
	}
	var sw struct {
		Message string      `json:"message"`
		Moved   bool        `json:"moved"`
		Builtin builtinJSON `json:"builtin"`
	}
	// A role it does not work in is refused, in words, and nothing moves.
	api.ok(w.admin, http.MethodPost, "agents/"+copy.ID+"/builtin-switch", map[string]any{"on": true, "role": "kitchen"}, &sw)
	if sw.Moved || sw.Builtin.On || !strings.Contains(sw.Message, "does not work in") {
		t.Errorf("switching on for a role it lacks: %+v", sw)
	}
	api.ok(w.admin, http.MethodPost, "agents/"+copy.ID+"/builtin-switch", map[string]any{"on": true, "role": roleMarketing}, &sw)
	if !sw.Moved || !sw.Builtin.On || !strings.Contains(sw.Builtin.Detail, roleMarketing) {
		t.Errorf("switching the Copywriter on: %+v", sw)
	}
	if out, _ := w.appMCP("events", w.admin, "events_promo_copywriter", map[string]any{}); !strings.Contains(out, "drafted by Copywriter") {
		t.Errorf("the events tool should agree the Copywriter is on: %s", out)
	}
	api.ok(w.admin, http.MethodPost, "agents/"+copy.ID+"/builtin-switch", map[string]any{"on": false}, &sw)
	if !sw.Moved || sw.Builtin.On {
		t.Errorf("switching the Copywriter off: %+v", sw)
	}

	var triage agentDetailJSON
	api.ok(w.admin, http.MethodPost, "agents/builtin", map[string]any{"kind": "inbox_triage"}, &triage)
	if triage.Builtin == nil || triage.Builtin.On || triage.Builtin.NeedsRole || !strings.Contains(triage.Builtin.Legacy, "built-in email intake") {
		t.Fatalf("a new Inbox Triage should be off, with the built-in intake's state: %+v", triage.Builtin)
	}
	id, _ := uuid.Parse(triage.ID)
	w.wrote(id, "switching triage on", func() {
		api.ok(w.admin, http.MethodPost, "agents/"+triage.ID+"/builtin-switch", map[string]any{"on": true}, &sw)
	})
	if !sw.Moved || !sw.Builtin.On || !strings.Contains(sw.Builtin.Legacy, "standing down") {
		t.Errorf("switching triage on: %+v", sw)
	}
	api.ok(w.admin, http.MethodGet, "agents/"+triage.ID, nil, &triage)
	if len(triage.Schedules) != 1 || triage.Schedules[0].Subjects != "email_intake" || triage.Schedules[0].CronExpr != "1,16,31,46 * * * *" {
		t.Errorf("triage schedule: %+v", triage.Schedules)
	}
	api.ok(w.admin, http.MethodPost, "agents/"+triage.ID+"/builtin-switch", map[string]any{"on": false}, &sw)
	if !sw.Moved || sw.Builtin.On || strings.Contains(sw.Builtin.Legacy, "standing down") {
		t.Errorf("switching triage off should hand the mailboxes back: %+v", sw)
	}
	api.ok(w.admin, http.MethodPost, "agents/"+triage.ID+"/builtin-switch", map[string]any{"on": true}, &sw)
	api.ok(w.admin, http.MethodGet, "agents/"+triage.ID, nil, &triage)
	if !sw.Builtin.On || len(triage.Schedules) != 1 || triage.Schedules[0].Paused {
		t.Errorf("switching triage back on should resume its one schedule: %+v %+v", sw, triage.Schedules)
	}

	// An agent an admin wrote has no switch.
	plain := w.agent("Promo Writer")
	if code, out := api.call(w.admin, http.MethodPost, "agents/"+plain.UserID.String()+"/builtin-switch", map[string]any{"on": true}, nil); code != http.StatusBadRequest {
		t.Errorf("switching a plain agent = %d %s", code, out)
	}
}
