package agents

// The console's agents API. Every handler here is a thin wrapper over the
// AgentService method the matching tool calls, so the permission checks,
// the validation and the version history are the tools' own. The admin
// routes are also refused for non-admins by the middleware; the two run
// routes are open to any signed-in person and the service decides what
// each may see (an admin every run, anyone else the runs about them).

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

const maxAgentBody = 256 << 10

// RegisterRoutes mounts the console API for the agents pages.
func (a *AgentsApp) RegisterRoutes(mux apps.Mux) {
	if a.signer == nil || a.svc == nil {
		return
	}
	registerConsoleRoutes(mux, a)
}

func registerConsoleRoutes(mux apps.Mux, a *AgentsApp) {
	admin := func(h func(http.ResponseWriter, *http.Request, *services.Caller)) http.Handler {
		return console.AdminJSON(a.pool, a.signer, withCaller(h))
	}
	anyone := func(h func(http.ResponseWriter, *http.Request, *services.Caller)) http.Handler {
		return console.JSON(a.pool, a.signer, withCaller(h))
	}
	const base = "/{slug}/api/"
	mux.Handle("GET "+base+"agents", admin(a.handleList))
	mux.Handle("POST "+base+"agents", admin(a.handleCreate))
	mux.Handle("GET "+base+"agents/meta", admin(a.handleMeta))
	mux.Handle("POST "+base+"agents/builtin", admin(a.handleAddBuiltin))
	mux.Handle("GET "+base+"agents/{id}", admin(a.handleGet))
	mux.Handle("PATCH "+base+"agents/{id}", admin(a.handleUpdate))
	mux.Handle("DELETE "+base+"agents/{id}", admin(a.handleDelete))
	mux.Handle("POST "+base+"agents/{id}/builtin-switch", admin(a.handleBuiltinSwitch))
	mux.Handle("POST "+base+"agents/{id}/schedules", admin(a.handleScheduleCreate))
	mux.Handle("PATCH "+base+"agent-schedules/{id}", admin(a.handleScheduleUpdate))
	mux.Handle("DELETE "+base+"agent-schedules/{id}", admin(a.handleScheduleDelete))
	mux.Handle("GET "+base+"agents/{id}/spend", admin(a.handleSpend))
	mux.Handle("GET "+base+"agents/{id}/signals", admin(a.handleSignals))
	mux.Handle("GET "+base+"agents/{id}/review", admin(a.handleReview))
	mux.Handle("GET "+base+"agents/{id}/versions", admin(a.handleVersions))
	mux.Handle("GET "+base+"agents/{id}/versions/{version}", admin(a.handleVersion))
	mux.Handle("POST "+base+"agents/{id}/versions/{version}/restore", admin(a.handleRestore))
	// Not admin-only: a person may read the runs that were about them.
	mux.Handle("GET "+base+"agent-runs", anyone(a.handleRuns))
	mux.Handle("GET "+base+"agent-runs/{id}", anyone(a.handleRun))
}

// withCaller hands a handler the signed-in caller, with the request
// marked as coming from the console for the version history.
func withCaller(h func(http.ResponseWriter, *http.Request, *services.Caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := auth.CallerFromContext(r.Context())
		if c == nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r.WithContext(WithChangeSource(r.Context(), SourceConsole)), c)
	}
}

// writeErr maps a service error to a response. A refusal the service
// worded for a person (a bad cron, a name taken) goes back as it is; a
// database or network failure is logged and answered without detail.
func writeErr(w http.ResponseWriter, r *http.Request, err error) {
	var pgErr *pgconn.PgError
	var netErr net.Error
	switch {
	case errors.Is(err, services.ErrForbidden):
		console.WriteErr(w, http.StatusForbidden, "Only admins can manage agents.")
	case errors.Is(err, ErrAgentNotFound), errors.Is(err, ErrVersionNotFound), errors.Is(err, ErrScheduleNotFound),
		errors.Is(err, models.ErrJobNotFound), errors.Is(err, services.ErrNotFound):
		console.WriteErr(w, http.StatusNotFound, "Not found.")
	case errors.As(err, &pgErr), errors.As(err, &netErr), errors.Is(err, pgx.ErrNoRows),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		slog.Error("agents console api", "path", r.URL.Path, "error", err)
		console.WriteErr(w, http.StatusInternalServerError, "Something went wrong. Try again.")
	default:
		console.WriteErr(w, http.StatusBadRequest, err.Error())
	}
}

func (a *AgentsApp) handleList(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	list, err := a.svc.List(r.Context(), c)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out := make([]agentDetailJSON, 0, len(list))
	for i := range list {
		row := agentDetailJSON{agentJSON: toAgentJSON(&list[i]), Schedules: []scheduleJSON{}}
		if sp, err := a.svc.Spend(r.Context(), c, list[i].UserID.String(), 1); err == nil {
			row.SpentToday = sp.TodayUSD
		}
		out = append(out, row)
	}
	console.WriteJSON(w, http.StatusOK, out)
}

type metaJSON struct {
	Tools       []toolJSON    `json:"tools"`
	Roles       []string      `json:"roles"`
	Models      []string      `json:"models"`
	SubjectSets []namedJSON   `json:"subject_sets"`
	Builtins    []builtinKind `json:"builtins"`
}

type namedJSON struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type builtinKind struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Summary   string `json:"summary"`
	NeedsRole bool   `json:"needs_role"`
}

// handleMeta is what the form needs to offer choices: the tools that can
// be granted with what each does, the roles, the model tiers, the groups
// a schedule can run over and the built-in kinds.
func (a *AgentsApp) handleMeta(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	roles, err := models.ListRoles(r.Context(), a.pool, c.TenantID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out := metaJSON{
		Tools: []toolJSON{}, Roles: []string{}, SubjectSets: []namedJSON{}, Builtins: []builtinKind{},
		Models: []string{"anthropic:haiku", "anthropic:sonnet", "anthropic:opus"},
	}
	for _, t := range GrantableTools() {
		out.Tools = append(out.Tools, toolJSON{Name: t.Name, Effect: string(t.Effect)})
	}
	for _, role := range roles {
		if role.Name != models.RoleMember && role.Name != models.RoleAdmin {
			out.Roles = append(out.Roles, role.Name)
		}
	}
	for _, set := range agenthooks.SubjectSets() {
		out.SubjectSets = append(out.SubjectSets, namedJSON{Name: set.Name, Description: set.Description})
	}
	for _, b := range agenthooks.Builtins() {
		out.Builtins = append(out.Builtins, builtinKind{Kind: b.Kind, Name: b.Name, Summary: b.Summary, NeedsRole: b.NeedsRole})
	}
	console.WriteJSON(w, http.StatusOK, out)
}

// agentBody is the form: every field optional on an edit.
type agentBody struct {
	Name           *string   `json:"name"`
	Charter        *string   `json:"charter"`
	Model          *string   `json:"model"`
	IconEmoji      *string   `json:"icon_emoji"`
	HomeChannel    *string   `json:"home_channel"`
	Enabled        *bool     `json:"enabled"`
	MaxTurnsPerRun *int      `json:"max_turns_per_run"`
	MaxRunsPerTask *int      `json:"max_runs_per_task"`
	DailyBudgetUSD *float64  `json:"daily_budget_usd"`
	Roles          *[]string `json:"roles"`
	Tools          *[]string `json:"tools"`
	Note           string    `json:"note"`
}

func (b *agentBody) edit() ConfigEdit {
	return ConfigEdit{
		UpdateInput: UpdateInput{
			Name: b.Name, Description: b.Charter, Model: b.Model, IconEmoji: b.IconEmoji, HomeChannel: b.HomeChannel,
			Enabled: b.Enabled, MaxTurnsPerRun: b.MaxTurnsPerRun, MaxRunsPerTask: b.MaxRunsPerTask, DailyBudgetUSD: b.DailyBudgetUSD,
		},
		Roles: b.Roles, Tools: b.Tools,
	}
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func (a *AgentsApp) handleCreate(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	var b agentBody
	if !console.ReadJSON(w, r, &b, maxAgentBody) {
		return
	}
	ctx := WithChangeNote(r.Context(), b.Note)
	d, err := a.svc.CreateConfigured(ctx, c, CreateInput{
		Name: deref(b.Name), Description: deref(b.Charter), Model: deref(b.Model), IconEmoji: deref(b.IconEmoji),
		HomeChannel: deref(b.HomeChannel), MaxTurnsPerRun: deref(b.MaxTurnsPerRun),
		MaxRunsPerTask: deref(b.MaxRunsPerTask), DailyBudgetUSD: b.DailyBudgetUSD,
	}, deref(b.Roles), deref(b.Tools))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	a.writeDetail(w, r, c, d.UserID)
}

func (a *AgentsApp) handleAddBuiltin(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	var b struct {
		Kind        string   `json:"kind"`
		Name        string   `json:"name"`
		Roles       []string `json:"roles"`
		HomeChannel string   `json:"home_channel"`
	}
	if !console.ReadJSON(w, r, &b, maxAgentBody) {
		return
	}
	d, _, err := a.svc.AddBuiltin(r.Context(), c, AddBuiltinInput{Kind: b.Kind, Name: b.Name, Roles: b.Roles, HomeChannel: b.HomeChannel})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	a.writeDetail(w, r, c, d.UserID)
}

func (a *AgentsApp) handleGet(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	if id, ok := console.PathUUID(w, r, "id"); ok {
		a.writeDetail(w, r, c, id)
	}
}

// writeDetail answers with an agent's page: the agent, its schedules,
// its built-in switch, its current version and today's spend.
func (a *AgentsApp) writeDetail(w http.ResponseWriter, r *http.Request, c *services.Caller, id uuid.UUID) {
	ctx, ref := r.Context(), id.String()
	d, err := a.svc.Get(ctx, c, ref)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out := agentDetailJSON{agentJSON: toAgentJSON(d), Schedules: []scheduleJSON{}}
	scheds, err := a.svc.ListSchedules(ctx, c, ref)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	for i := range scheds {
		out.Schedules = append(out.Schedules, toScheduleJSON(&scheds[i]))
	}
	st, err := a.svc.BuiltinState(ctx, c, ref)
	if err != nil {
		// The page still opens; the switch says why it can't be read.
		slog.Warn("reading built-in agent state", "agent_id", id, "error", err)
		st = &BuiltinState{Kind: d.BuiltinKind, Detail: "Its status could not be read just now."}
	}
	if st != nil {
		b := builtinJSON(*st)
		out.Builtin = &b
	}
	if _, versions, err := a.svc.ListVersions(ctx, c, ref); err == nil && len(versions) > 0 {
		out.Version = versions[0].Version
	}
	if sp, err := a.svc.Spend(ctx, c, ref, 1); err == nil {
		out.SpentToday = sp.TodayUSD
	}
	console.WriteJSON(w, http.StatusOK, out)
}

func (a *AgentsApp) handleUpdate(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	var b agentBody
	if !console.ReadJSON(w, r, &b, maxAgentBody) {
		return
	}
	if _, err := a.svc.SaveConfig(WithChangeNote(r.Context(), b.Note), c, id.String(), b.edit()); err != nil {
		writeErr(w, r, err)
		return
	}
	a.writeDetail(w, r, c, id)
}

func (a *AgentsApp) handleDelete(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	if _, err := a.svc.Delete(r.Context(), c, id.String()); err != nil {
		writeErr(w, r, err)
		return
	}
	console.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *AgentsApp) handleBuiltinSwitch(w http.ResponseWriter, r *http.Request, c *services.Caller) {
	id, ok := console.PathUUID(w, r, "id")
	if !ok {
		return
	}
	var b struct {
		On   bool   `json:"on"`
		Role string `json:"role"`
	}
	if !console.ReadJSON(w, r, &b, maxAgentBody) {
		return
	}
	msg, err := a.svc.SwitchBuiltin(r.Context(), c, id.String(), b.On, b.Role)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	st, err := a.svc.BuiltinState(r.Context(), c, id.String())
	if err != nil || st == nil {
		writeErr(w, r, errors.Join(err, services.ErrNotFound))
		return
	}
	// The owning app answers a request it won't carry out in words
	// rather than with an error (as its tool does), so the page is told
	// whether the switch actually moved.
	console.WriteJSON(w, http.StatusOK, map[string]any{"message": msg, "moved": st.On == b.On, "builtin": builtinJSON(*st)})
}

func queryInt(r *http.Request, key string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(key))
	return n
}
