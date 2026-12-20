package agents

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/apps/task"
)

// The console's Triggers tab: list, create, edit, switch off and delete an
// agent's bindings through the same service the tools use, with the same
// refusals.
func TestConsole_TriggerBindings(t *testing.T) {
	w := newWorld(t)
	api := w.console()
	a := w.agent("Promo Writer", "list_tasks")
	id := a.UserID.String()

	var meta metaJSON
	api.ok(w.admin, http.MethodGet, "agents/meta", nil, &meta)
	var schedule *triggerKindJSON
	for i := range meta.TriggerKinds {
		if meta.TriggerKinds[i].Name == "schedule" {
			schedule = &meta.TriggerKinds[i]
		}
	}
	if schedule == nil || schedule.Description == "" || len(schedule.Settings) < 3 {
		t.Fatalf("meta should carry each kind's description and settings schema: %+v", meta.TriggerKinds)
	}

	var made triggerJSON
	api.ok(w.admin, http.MethodPost, "agents/"+id+"/triggers", map[string]any{
		"kind": "schedule", "role": roleMarketing, "settings": json.RawMessage(salesTax),
	}, &made)
	if made.Kind != "schedule" || made.Role != roleMarketing || !made.Enabled || made.Status != "ok" || made.Personal {
		t.Fatalf("created binding: %+v", made)
	}
	var list []triggerJSON
	api.ok(w.admin, http.MethodGet, "agents/"+id+"/triggers", nil, &list)
	if len(list) != 1 || list[0].ID != made.ID || !strings.Contains(string(list[0].Settings), "sales tax") {
		t.Fatalf("list = %+v", list)
	}

	// Settings are validated by the kind, server side.
	if code, out := api.call(w.admin, http.MethodPost, "agents/"+id+"/triggers", map[string]any{
		"kind": "schedule", "role": roleMarketing, "settings": map[string]any{"cron": "not a cron", "title": "x {date}"},
	}, nil); code != http.StatusBadRequest {
		t.Errorf("a bad cron = %d %s", code, out)
	}
	if code, out := api.call(w.admin, http.MethodPost, "agents/"+id+"/triggers", map[string]any{"kind": "nope", "role": roleMarketing}, nil); code != http.StatusBadRequest {
		t.Errorf("an unknown kind = %d %s", code, out)
	}

	// Switch off, change settings, then on again.
	var edited triggerJSON
	api.ok(w.admin, http.MethodPatch, "agent-triggers/"+made.ID, map[string]any{"enabled": false}, &edited)
	if edited.Enabled {
		t.Errorf("the binding should be off: %+v", edited)
	}
	api.ok(w.admin, http.MethodPatch, "agent-triggers/"+made.ID, map[string]any{
		"enabled": true, "settings": map[string]any{"cron": "0 9 * * 1", "title": "Weekly review {date}"},
	}, &edited)
	if !edited.Enabled || !strings.Contains(string(edited.Settings), "Weekly review") {
		t.Errorf("edited binding: %+v", edited)
	}

	// A personal kind shows how many people opted in.
	var mail triggerJSON
	api.ok(w.admin, http.MethodPost, "agents/"+id+"/triggers", map[string]any{"kind": task.TriggerEmailNewMail, "role": roleMarketing}, &mail)
	w.mustMCP(w.maya, "set_trigger_optin", map[string]any{"binding_id": mail.ID, "enabled": true})
	api.ok(w.admin, http.MethodGet, "agents/"+id+"/triggers", nil, &list)
	for _, tr := range list {
		if tr.ID == mail.ID && (!tr.Personal || tr.OptedIn != 1) {
			t.Errorf("the mail binding should be personal with one person opted in: %+v", tr)
		}
	}

	api.ok(w.admin, http.MethodDelete, "agent-triggers/"+made.ID, nil, nil)
	api.ok(w.admin, http.MethodGet, "agents/"+id+"/triggers", nil, &list)
	if len(list) != 1 || list[0].ID != mail.ID {
		t.Errorf("after the delete: %+v", list)
	}
	if code, _ := api.call(w.admin, http.MethodDelete, "agent-triggers/"+made.ID, nil, nil); code != http.StatusNotFound {
		t.Errorf("deleting twice = %d, want 404", code)
	}
}
