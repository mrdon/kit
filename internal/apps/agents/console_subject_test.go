package agents

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A run about one person: the console API gives an admin its status, cost
// and tokens, and neither transcript nor summary; the person gets both;
// anyone else gets nothing.
func TestConsole_ASubjectRunsTranscriptIsTheirsAlone(t *testing.T) {
	w := newWorld(t)
	api := w.console()
	a := w.agent("Helper")
	w.llm.script(
		callTool("get_memory", map[string]any{"name": "SECRET-IN-TRANSCRIPT"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "SUMMARY-ABOUT-OMAR", "outcome": OutcomeDone}),
	)
	w.subjectRun(a.UserID, w.omar)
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
