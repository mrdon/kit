package task

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// mailSettingsView is the JSON the Tasks settings page reads and writes:
// the agents that offer to triage this person's mail, with their own yes or
// no for each, and whether they have a mailbox connected to read.
type mailSettingsView struct {
	HasMailbox bool            `json:"has_mailbox"`
	Triggers   []intakeTrigger `json:"triggers"`
	// Handoff is the person's own handoff list; HandoffChoices the agents
	// they could add to it (those they could assign a task to).
	Handoff        []HandoffTarget `json:"handoff_targets"`
	HandoffChoices []HandoffTarget `json:"handoff_choices"`
}

func (a *TaskApp) handleGetMailSettings(w http.ResponseWriter, r *http.Request) {
	caller := auth.CallerFromContext(r.Context())
	triggers, err := a.intakeTriggers(r.Context(), caller.TenantID, caller.UserID)
	if err != nil {
		taskErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	handoff, err := a.svc.ListHandoffTargets(r.Context(), caller)
	if err == nil {
		var choices []HandoffTarget
		if choices, err = a.svc.HandoffCandidates(r.Context(), caller); err == nil {
			taskJSON(w, http.StatusOK, mailSettingsView{
				HasMailbox: a.callerHasMailbox(r, caller.TenantID, caller.UserID),
				Triggers:   triggers, Handoff: handoff, HandoffChoices: choices,
			})
			return
		}
	}
	taskErr(w, http.StatusInternalServerError, "internal error")
}

type mailSettingsPutBody struct {
	// Triggers maps a binding id to the person's opt-in for it. Bindings
	// left out are not changed.
	Triggers map[string]bool `json:"triggers"`
	// Handoff, when present, is the whole handoff list as agent ids: the
	// list is made to match it. Left out, the list is not changed.
	Handoff *[]string `json:"handoff_targets"`
}

func (a *TaskApp) handlePutMailSettings(w http.ResponseWriter, r *http.Request) {
	caller := auth.CallerFromContext(r.Context())
	var body mailSettingsPutBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		taskErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	for _, on := range body.Triggers {
		if on && !a.callerHasMailbox(r, caller.TenantID, caller.UserID) {
			taskErr(w, http.StatusBadRequest, "Connect an email integration before turning on mail triage.")
			return
		}
	}
	switch err := a.setIntakeTriggers(r.Context(), caller.TenantID, caller.UserID, body.Triggers); {
	case errors.Is(err, errNoSuchTrigger):
		taskErr(w, http.StatusBadRequest, "That mail triage is no longer available.")
		return
	case err != nil:
		taskErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if body.Handoff != nil {
		if msg := a.setHandoff(r, caller, *body.Handoff); msg != "" {
			taskErr(w, http.StatusBadRequest, msg)
			return
		}
	}
	a.handleGetMailSettings(w, r)
}

// setHandoff makes the person's own handoff list the one given, adding
// only agents they could assign to; it returns a message for the person
// when it cannot.
func (a *TaskApp) setHandoff(r *http.Request, caller *services.Caller, want []string) string {
	ctx := r.Context()
	have, err := a.svc.ListHandoffTargets(ctx, caller)
	if err != nil {
		return "Could not read your handoff list."
	}
	keep := map[string]bool{}
	for _, id := range want {
		keep[id] = true
	}
	for _, t := range have {
		if !keep[t.AgentUserID.String()] {
			if _, err := a.svc.RemoveHandoffTarget(ctx, caller, t.AgentUserID.String()); err != nil {
				return "Could not update your handoff list."
			}
		}
		delete(keep, t.AgentUserID.String())
	}
	for id := range keep {
		if _, err := a.svc.AddHandoffTarget(ctx, caller, id); err != nil {
			if errors.Is(err, ErrHandoffNoSuchAgent) || errors.Is(err, ErrHandoffNotAssignable) {
				return "You can only add an agent you could assign a task to yourself."
			}
			return "Could not update your handoff list."
		}
	}
	return ""
}

// callerHasMailbox reports whether the caller has an email integration
// configured — the page uses it to nudge them to set one up first.
func (a *TaskApp) callerHasMailbox(r *http.Request, tenantID, userID uuid.UUID) bool {
	uid := userID
	integ, err := models.GetIntegration(r.Context(), a.svc.pool, tenantID, email.Provider, email.AuthType, &uid)
	return err == nil && integ != nil
}
