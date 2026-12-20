package task

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
)

// emailIntakeView is the JSON shape the console panel reads/writes. The
// default_instructions field is read-only preview of the baked triage prose the
// user is extending; only extra_instructions is stored.
//
// last_run_at is when a scan last completed (what the console shows and what
// the schedule is evaluated against); last_scanned_at is how far into the
// mailbox it has read, which is an email date and can lag well behind.
type emailIntakeView struct {
	Enabled             bool       `json:"enabled"`
	Schedule            string     `json:"schedule"`
	ExtraInstructions   string     `json:"extra_instructions"`
	LastScannedAt       *time.Time `json:"last_scanned_at"`
	LastRunAt           *time.Time `json:"last_run_at"`
	HasMailbox          bool       `json:"has_mailbox"`
	DefaultInstructions string     `json:"default_instructions"`
	// Triggers are the agents that offer to triage this person's mail
	// (email.new_mail bindings), with their own yes or no for each.
	Triggers []intakeTrigger `json:"triggers"`
}

func (a *TaskApp) handleGetEmailIntake(w http.ResponseWriter, r *http.Request) {
	caller := auth.CallerFromContext(r.Context())

	view := emailIntakeView{
		Schedule:            defaultIntakeSchedule,
		HasMailbox:          a.callerHasMailbox(r, caller.TenantID, caller.UserID),
		DefaultInstructions: defaultEmailIntakeInstructions(),
	}

	triggers, terr := a.intakeTriggers(r.Context(), caller.TenantID, caller.UserID)
	if terr != nil {
		taskErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	view.Triggers = triggers

	row, err := models.GetEmailIntake(r.Context(), a.svc.pool, caller.TenantID, caller.UserID)
	switch {
	case errors.Is(err, models.ErrEmailIntakeNotFound):
		// Never opted in — return the defaults already set on view.
	case err != nil:
		taskErr(w, http.StatusInternalServerError, "internal error")
		return
	default:
		view.Enabled = row.Enabled
		view.Schedule = row.Schedule
		view.ExtraInstructions = row.ExtraInstructions
		view.LastScannedAt = row.LastScannedAt
		view.LastRunAt = row.LastRunAt
	}
	taskJSON(w, http.StatusOK, view)
}

type emailIntakePutBody struct {
	Enabled           bool   `json:"enabled"`
	Schedule          string `json:"schedule"`
	ExtraInstructions string `json:"extra_instructions"`
	// Triggers maps a binding id to the person's opt-in for it. Bindings
	// left out are not changed.
	Triggers map[string]bool `json:"triggers"`
}

func (a *TaskApp) handlePutEmailIntake(w http.ResponseWriter, r *http.Request) {
	caller := auth.CallerFromContext(r.Context())
	var body emailIntakePutBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		taskErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	// Can't scan a mailbox that isn't connected — refuse to enable without one.
	if body.Enabled && !a.callerHasMailbox(r, caller.TenantID, caller.UserID) {
		taskErr(w, http.StatusBadRequest, "Connect an email integration before enabling intake.")
		return
	}

	schedule := strings.TrimSpace(body.Schedule)
	if schedule == "" {
		schedule = defaultIntakeSchedule
	}
	// Validate the cron up front so a bad expression can't silently wedge the
	// sweep (emailIntakeDue treats a parse error as not-due).
	if _, err := models.NextCronRun(schedule, "UTC", time.Now()); err != nil {
		taskErr(w, http.StatusBadRequest, "invalid schedule — use cron syntax like '0 7 * * *'")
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

	row, err := models.UpsertEmailIntake(r.Context(), a.svc.pool, caller.TenantID, caller.UserID,
		body.Enabled, schedule, strings.TrimSpace(body.ExtraInstructions))
	if err != nil {
		taskErr(w, http.StatusInternalServerError, "internal error")
		return
	}

	triggers, terr := a.intakeTriggers(r.Context(), caller.TenantID, caller.UserID)
	if terr != nil {
		taskErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	taskJSON(w, http.StatusOK, emailIntakeView{
		Triggers:            triggers,
		Enabled:             row.Enabled,
		Schedule:            row.Schedule,
		ExtraInstructions:   row.ExtraInstructions,
		LastScannedAt:       row.LastScannedAt,
		LastRunAt:           row.LastRunAt,
		HasMailbox:          a.callerHasMailbox(r, caller.TenantID, caller.UserID),
		DefaultInstructions: defaultEmailIntakeInstructions(),
	})
}

// handleRunEmailIntake triggers a one-off scan for the caller's mailbox now,
// for testing. Runs in the background; the response only confirms it started.
func (a *TaskApp) handleRunEmailIntake(w http.ResponseWriter, r *http.Request) {
	caller := auth.CallerFromContext(r.Context())
	err := a.triggerEmailIntakeNow(r.Context(), caller.TenantID, caller.UserID)
	switch {
	case errors.Is(err, models.ErrEmailIntakeNotFound):
		taskErr(w, http.StatusBadRequest, "Save your intake settings first, then run a scan.")
	case errors.Is(err, errIntakeTriageOn):
		taskErr(w, http.StatusConflict, "An inbox-triage agent reads this workspace’s mail on its own schedule, so there is nothing to scan by hand.")
	case errors.Is(err, errIntakeBusy):
		taskErr(w, http.StatusConflict, "A scan is already running — give it a moment.")
	case errors.Is(err, errIntakeUnavailable):
		taskErr(w, http.StatusServiceUnavailable, "Email intake isn’t available right now.")
	case err != nil:
		taskErr(w, http.StatusInternalServerError, "internal error")
	default:
		taskJSON(w, http.StatusAccepted, map[string]any{"status": "started"})
	}
}

// callerHasMailbox reports whether the caller has an email integration
// configured — the panel uses it to nudge them to set one up first.
func (a *TaskApp) callerHasMailbox(r *http.Request, tenantID, userID uuid.UUID) bool {
	uid := userID
	integ, err := models.GetIntegration(r.Context(), a.svc.pool, tenantID, email.Provider, email.AuthType, &uid)
	return err == nil && integ != nil
}
