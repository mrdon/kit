package agents

// Console API: runs, spend, signals, reviews, versions and schedules.

import (
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/services"
)

// handleRuns lists runs. The service decides what the caller sees: an
// admin every run (without the summary of a run about a person), anyone
// else the runs about themself.
func (a *AgentsApp) handleRuns(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	q := r.URL.Query()
	taskID, err := parseTaskID(q.Get("task"))
	if err != nil {
		console.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	limit := queryInt(r, "limit")
	if limit == 0 {
		limit = 50
	}
	runs, err := a.svc.ListRunsFiltered(r.Context(), c, RunFilter{Agent: q.Get("agent"), TaskID: taskID, Limit: limit})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	names, versions := map[uuid.UUID]string{}, a.svc.VersionsInForce(r.Context(), c.TenantID, runs)
	out := make([]runJSON, 0, len(runs))
	for i := range runs {
		out = append(out, a.svc.toRunJSON(r.Context(), c, &runs[i], names, versions))
	}
	console.WriteJSON(w, http.StatusOK, out)
}

// handleRun shows one run through GetRun, the method get_agent_run uses:
// the transcript comes back only for a caller who may read it, and is
// rendered by the shared formatter, which leaves thinking signatures out.
func (a *AgentsApp) handleRun(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	run, events, err := a.svc.GetRun(r.Context(), c, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	versions := a.svc.VersionsInForce(r.Context(), c.TenantID, []Run{*run})
	out := runDetailJSON{
		runJSON:            a.svc.toRunJSON(r.Context(), c, run, map[uuid.UUID]string{}, versions),
		Transcript:         services.FormatSessionEvents(events),
		TranscriptWithheld: !mayReadTranscript(c, run),
		Signals:            []runSignalJSON{},
	}
	if out.TranscriptWithheld {
		out.Transcript = ""
	}
	// Signals are for reviewing agents, so for admins; the error for
	// anyone else is expected and means "none".
	if signals, err := a.svc.RunSignals(r.Context(), c, id); err == nil {
		for _, g := range signals {
			out.Signals = append(out.Signals, runSignalJSON{
				Kind: g.Kind, Label: services.SignalLabel(g.Kind), Detail: g.Detail, Quantity: g.Quantity, At: g.At,
			})
		}
	}
	console.WriteJSON(w, http.StatusOK, out)
}

func (a *AgentsApp) handleSpend(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	sp, err := a.svc.Spend(r.Context(), c, id.String(), queryInt(r, "days"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	type day struct {
		Day     string  `json:"day"`
		CostUSD float64 `json:"cost_usd"`
		Runs    int     `json:"runs"`
		Skipped int     `json:"skipped"`
	}
	days := make([]day, 0, len(sp.Days))
	for _, d := range sp.Days {
		days = append(days, day(d))
	}
	console.WriteJSON(w, http.StatusOK, map[string]any{
		"daily_budget_usd": sp.DailyBudgetUSD, "timezone": sp.Timezone, "today_usd": sp.TodayUSD, "days": days,
	})
}

func (a *AgentsApp) handleSignals(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	reports, err := a.svc.SignalReports(r.Context(), c, id.String(), queryInt(r, "days"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	labels := map[string]string{}
	for kind := range reports[0].Signals {
		labels[kind] = services.SignalLabel(kind)
	}
	rate, answered, ok := reports[0].RejectionRate()
	out := map[string]any{"report": reports[0], "labels": labels, "troubles": services.TroubleSignals()}
	if ok {
		out["rejection_rate"], out["answered"] = rate, answered
	}
	console.WriteJSON(w, http.StatusOK, out)
}

// handleReview returns the agent's latest stored review, or the one
// named by ?id= (the link on a review card). null when there is none.
func (a *AgentsApp) handleReview(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	var reviewID *uuid.UUID
	if raw := r.URL.Query().Get("id"); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			console.WriteErr(w, http.StatusBadRequest, "invalid review id")
			return
		}
		reviewID = &parsed
	}
	d, err := a.svc.Review(r.Context(), c, id.String(), reviewID)
	switch {
	case err != nil:
		writeErr(w, r, err)
	case d == nil && reviewID != nil:
		console.WriteErr(w, http.StatusNotFound, "Not found.")
	case d == nil:
		console.WriteJSON(w, http.StatusOK, nil)
	default:
		console.WriteJSON(w, http.StatusOK, toReviewJSON(d))
	}
}

func (a *AgentsApp) handleVersions(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	_, versions, err := a.svc.ListVersions(r.Context(), c, id.String())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out := make([]versionJSON, 0, len(versions))
	for i := range versions {
		out = append(out, toVersionJSON(&versions[i]))
	}
	console.WriteJSON(w, http.StatusOK, out)
}

// pathVersion reads the {version} path value.
func pathVersion(w http.ResponseWriter, r *http.Request) (uuid.UUID, int, bool) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return uuid.Nil, 0, false
	}
	n, err := strconv.Atoi(r.PathValue("version"))
	if err != nil || n < 1 {
		console.WriteErr(w, http.StatusBadRequest, "invalid version")
		return uuid.Nil, 0, false
	}
	return id, n, true
}

func (a *AgentsApp) handleVersion(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, n, ok := pathVersion(w, r)
	if !ok {
		return
	}
	_, v, changes, err := a.svc.GetVersion(r.Context(), c, id.String(), n)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if changes == nil {
		changes = []services.ConfigChange{}
	}
	console.WriteJSON(w, http.StatusOK, versionDetailJSON{versionJSON: toVersionJSON(v), Config: v.Config, Changes: changes})
}

func (a *AgentsApp) handleRestore(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, n, ok := pathVersion(w, r)
	if !ok {
		return
	}
	var b struct {
		Note string `json:"note"`
	}
	if !console.ReadJSON(w, r, &b, maxAgentBody) {
		return
	}
	res, err := a.svc.Restore(WithChangeNote(r.Context(), b.Note), c, id.String(), n)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out := map[string]any{"version": 0, "notes": nonNil(res.Notes)}
	if res.Version != nil {
		out["version"] = res.Version.Version
	}
	console.WriteJSON(w, http.StatusOK, out)
}

type scheduleBody struct {
	Name         *string `json:"name"`
	CronExpr     *string `json:"cron_expr"`
	Instructions *string `json:"instructions"`
	Subjects     string  `json:"subjects"`
	Paused       *bool   `json:"paused"`
	Note         string  `json:"note"`
}

func (a *AgentsApp) handleScheduleCreate(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	var b scheduleBody
	if !console.ReadJSON(w, r, &b, maxAgentBody) {
		return
	}
	sched, err := a.svc.CreateSchedule(WithChangeNote(r.Context(), b.Note), c, ScheduleInput{
		Agent: id.String(), Name: deref(b.Name), CronExpr: deref(b.CronExpr),
		Instructions: deref(b.Instructions), Subjects: b.Subjects,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	console.WriteJSON(w, http.StatusOK, toScheduleJSON(sched))
}

func (a *AgentsApp) handleScheduleUpdate(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	var b scheduleBody
	if !console.ReadJSON(w, r, &b, maxAgentBody) {
		return
	}
	sched, err := a.svc.UpdateSchedule(WithChangeNote(r.Context(), b.Note), c, id, ScheduleUpdate{
		CronExpr: b.CronExpr, Instructions: b.Instructions, Name: b.Name, Paused: b.Paused,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	console.WriteJSON(w, http.StatusOK, toScheduleJSON(sched))
}

func (a *AgentsApp) handleScheduleDelete(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	if _, err := a.svc.UpdateSchedule(r.Context(), c, id, ScheduleUpdate{Delete: true}); err != nil {
		writeErr(w, r, err)
		return
	}
	console.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}
