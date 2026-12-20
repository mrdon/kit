package agents

// Console API: an agent's trigger bindings. Thin over the same service
// the trigger tools use (trigger_service.go), so the console, the agent
// tools and MCP make and refuse the same bindings.

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/services"
)

type triggerJSON struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	AgentID  string `json:"agent_id"`
	Role     string `json:"role"`
	Enabled  bool   `json:"enabled"`
	Status   string `json:"status"`
	Error    string `json:"last_error"`
	Personal bool   `json:"personal"`
	// OptedIn is how many people have switched a personal binding on.
	OptedIn      int             `json:"opted_in"`
	Settings     json.RawMessage `json:"settings"`
	LastPolledAt *time.Time      `json:"last_polled_at"`
}

func toTriggerJSON(v *BindingView) triggerJSON {
	settings := v.Settings
	if len(settings) == 0 {
		settings = json.RawMessage(`{}`)
	}
	return triggerJSON{
		ID: v.ID.String(), Kind: v.Kind, AgentID: v.AgentUserID.String(), Role: v.RoleName,
		Enabled: v.Enabled, Status: v.Status, Error: v.LastError, Personal: v.Personal,
		OptedIn: v.OptedInCount, Settings: settings, LastPolledAt: v.LastPolled,
	}
}

type triggerKindJSON struct {
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	Settings       json.RawMessage `json:"settings"`
	Personal       bool            `json:"personal"`
	SingleBinding  bool            `json:"single_binding"`
	UntrustedInput bool            `json:"untrusted_input"`
}

func triggerKinds() []triggerKindJSON {
	out := []triggerKindJSON{}
	for _, k := range agenthooks.TriggerKinds() {
		schema := k.Settings
		if len(schema) == 0 {
			schema = json.RawMessage(`{}`)
		}
		out = append(out, triggerKindJSON{
			Name: k.Name, Description: k.Description, Settings: schema, Personal: k.Personal,
			SingleBinding: k.SingleBinding, UntrustedInput: k.UntrustedInput,
		})
	}
	return out
}

// triggerBody is the form: every field but kind optional on an edit.
type triggerBody struct {
	Kind     string          `json:"kind"`
	Role     *string         `json:"role"`
	Settings json.RawMessage `json:"settings"`
	Enabled  *bool           `json:"enabled"`
}

// settingsOrNil treats an absent or null settings field as "leave alone".
func (b *triggerBody) settingsOrNil() json.RawMessage {
	if string(b.Settings) == "null" {
		return nil
	}
	return b.Settings
}

func (a *AgentsApp) handleTriggerList(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	vs, err := a.svc.ListBindings(r.Context(), c, "", id.String())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out := make([]triggerJSON, 0, len(vs))
	for i := range vs {
		out = append(out, toTriggerJSON(&vs[i]))
	}
	console.WriteJSON(w, http.StatusOK, out)
}

func (a *AgentsApp) handleTriggerCreate(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	var b triggerBody
	if !console.ReadJSON(w, r, &b, maxAgentBody) {
		return
	}
	agent := id.String()
	if _, err := a.svc.Get(r.Context(), c, agent); err != nil {
		writeErr(w, r, err)
		return
	}
	created, err := a.svc.CreateBinding(r.Context(), c, BindingInput{
		Kind: b.Kind, Agent: &agent, Role: b.Role, Settings: b.settingsOrNil(), Enabled: b.Enabled,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	a.writeTrigger(w, r, c, created)
}

func (a *AgentsApp) handleTriggerUpdate(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	var b triggerBody
	if !console.ReadJSON(w, r, &b, maxAgentBody) {
		return
	}
	updated, err := a.svc.UpdateBinding(r.Context(), c, id, BindingInput{
		Role: b.Role, Settings: b.settingsOrNil(), Enabled: b.Enabled,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	a.writeTrigger(w, r, c, updated)
}

func (a *AgentsApp) handleTriggerDelete(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	if err := a.svc.DeleteBinding(r.Context(), c, id); err != nil {
		writeErr(w, r, err)
		return
	}
	console.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// writeTrigger answers with one binding as the caller sees it.
func (a *AgentsApp) writeTrigger(w http.ResponseWriter, r *http.Request, c *services.Caller, b *TriggerBinding) {
	k, _ := agenthooks.TriggerKindByName(b.Kind)
	v := BindingView{TriggerBinding: *b, Personal: k.Personal, CanEdit: true}
	a.svc.decorate(r.Context(), c, &v)
	console.WriteJSON(w, http.StatusOK, toTriggerJSON(&v))
}
