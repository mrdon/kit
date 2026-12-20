package task

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
)

// mailSettingsView is the JSON the Tasks settings page reads and writes:
// the agents that offer to triage this person's mail, with their own yes or
// no for each, and whether they have a mailbox connected to read.
type mailSettingsView struct {
	HasMailbox bool            `json:"has_mailbox"`
	Triggers   []intakeTrigger `json:"triggers"`
}

func (a *TaskApp) handleGetMailSettings(w http.ResponseWriter, r *http.Request) {
	caller := auth.CallerFromContext(r.Context())
	triggers, err := a.intakeTriggers(r.Context(), caller.TenantID, caller.UserID)
	if err != nil {
		taskErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	taskJSON(w, http.StatusOK, mailSettingsView{
		HasMailbox: a.callerHasMailbox(r, caller.TenantID, caller.UserID),
		Triggers:   triggers,
	})
}

type mailSettingsPutBody struct {
	// Triggers maps a binding id to the person's opt-in for it. Bindings
	// left out are not changed.
	Triggers map[string]bool `json:"triggers"`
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
	a.handleGetMailSettings(w, r)
}

// callerHasMailbox reports whether the caller has an email integration
// configured — the page uses it to nudge them to set one up first.
func (a *TaskApp) callerHasMailbox(r *http.Request, tenantID, userID uuid.UUID) bool {
	uid := userID
	integ, err := models.GetIntegration(r.Context(), a.svc.pool, tenantID, email.Provider, email.AuthType, &uid)
	return err == nil && integ != nil
}
