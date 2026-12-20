package agents

// The JSON the console's agent pages read and write. Lists are never
// null: the pages map over them.

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/services"
)

type toolJSON struct {
	Name string `json:"name"`
	// Effect is read, write_internal or external: what calling it does.
	Effect string `json:"effect"`
}

type agentJSON struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	Charter        string     `json:"charter"`
	Model          string     `json:"model"`
	IconEmoji      string     `json:"icon_emoji"`
	HomeChannel    string     `json:"home_channel"`
	Enabled        bool       `json:"enabled"`
	MaxTurnsPerRun int        `json:"max_turns_per_run"`
	MaxRunsPerTask int        `json:"max_runs_per_task"`
	DailyBudgetUSD float64    `json:"daily_budget_usd"`
	Roles          []string   `json:"roles"`
	Tools          []toolJSON `json:"tools"`
	BuiltinKind    string     `json:"builtin_kind"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

func toAgentJSON(d *AgentDetail) agentJSON {
	out := agentJSON{
		ID: d.UserID.String(), Name: d.Name, Charter: d.Description, Model: d.DefaultModel,
		IconEmoji: d.IconEmoji, HomeChannel: d.HomeChannel, Enabled: d.Enabled,
		MaxTurnsPerRun: d.MaxTurnsPerRun, MaxRunsPerTask: d.MaxRunsPerTask, DailyBudgetUSD: d.DailyBudgetUSD,
		Roles: nonNil(d.Roles), Tools: make([]toolJSON, 0, len(d.Granted)),
		BuiltinKind: d.BuiltinKind, UpdatedAt: d.UpdatedAt,
	}
	for _, t := range d.Granted {
		effect, _ := ToolEffect(t)
		out.Tools = append(out.Tools, toolJSON{Name: t, Effect: string(effect)})
	}
	return out
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

type scheduleJSON struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	CronExpr     string     `json:"cron_expr"`
	Timezone     string     `json:"timezone"`
	Instructions string     `json:"instructions"`
	Subjects     string     `json:"subjects"`
	Paused       bool       `json:"paused"`
	NextRunAt    *time.Time `json:"next_run_at"`
	LastRunAt    *time.Time `json:"last_run_at"`
	LastError    string     `json:"last_error"`
}

func toScheduleJSON(s *Schedule) scheduleJSON {
	out := scheduleJSON{
		ID: s.ID.String(), Name: s.Name, CronExpr: s.CronExpr, Timezone: s.Timezone,
		Instructions: s.Instructions, Subjects: s.Subjects, Paused: s.Paused,
		LastRunAt: s.LastRunAt, LastError: s.LastError,
	}
	if !s.Paused && !s.NextRunAt.IsZero() {
		out.NextRunAt = &s.NextRunAt
	}
	return out
}

type builtinJSON struct {
	Kind      string `json:"kind"`
	Summary   string `json:"summary"`
	On        bool   `json:"on"`
	Detail    string `json:"detail"`
	Legacy    string `json:"legacy"`
	NeedsRole bool   `json:"needs_role"`
	CanSwitch bool   `json:"can_switch"`
}

type agentDetailJSON struct {
	agentJSON
	Schedules []scheduleJSON `json:"schedules"`
	Builtin   *builtinJSON   `json:"builtin"`
	// Version is the configuration version now in force; 0 before any.
	Version    int     `json:"version"`
	SpentToday float64 `json:"spent_today_usd"`
}

type runJSON struct {
	ID        string `json:"id"`
	AgentID   string `json:"agent_id"`
	AgentName string `json:"agent_name"`
	TaskID    string `json:"task_id"`
	Trigger   string `json:"trigger"`
	Status    string `json:"status"`
	// Subject is the name of the person the run was about; empty when it
	// had none. AboutMe is true when that person is the reader.
	Subject          string  `json:"subject"`
	AboutMe          bool    `json:"about_me"`
	Model            string  `json:"model"`
	CostUSD          float64 `json:"cost_usd"`
	TokensIn         int64   `json:"tokens_in"`
	TokensOut        int64   `json:"tokens_out"`
	TokensCacheRead  int64   `json:"tokens_cache_read"`
	TokensCacheWrite int64   `json:"tokens_cache_write"`
	// KeySource is whose Anthropic key paid: tenant, global or mixed.
	KeySource string `json:"key_source"`
	KeySuffix string `json:"key_suffix"`
	// DurationMS is start to finish; null while it runs or if it never started.
	DurationMS *int64 `json:"duration_ms"`
	Summary    string `json:"summary"`
	// SummaryWithheld: the run was about someone else, so what it wrote
	// is not shown.
	SummaryWithheld bool       `json:"summary_withheld"`
	Error           string     `json:"error"`
	Version         int        `json:"version"`
	CreatedAt       time.Time  `json:"created_at"`
	StartedAt       *time.Time `json:"started_at"`
	FinishedAt      *time.Time `json:"finished_at"`
}

// toRunJSON renders a run the service already filtered for this caller
// (ListRunsFiltered, GetRun): the summary of someone else's run is gone
// before it gets here.
func (s *AgentService) toRunJSON(ctx context.Context, c *services.Caller, r *Run, names map[uuid.UUID]string, versions map[uuid.UUID]int) runJSON {
	v := s.runView(ctx, r, names)
	out := runJSON{
		ID: v.ID, AgentID: r.AgentUserID.String(), AgentName: v.AgentName, TaskID: v.TaskID,
		Trigger: r.Trigger, Status: r.Status, Subject: v.Subject, AboutMe: isRunSubject(c, r),
		Model: r.Model, CostUSD: r.CostUSD, TokensIn: r.InputTokens, TokensOut: r.OutputTokens,
		TokensCacheRead: r.CacheReadTokens, TokensCacheWrite: r.CacheWriteTokens,
		KeySource: r.KeySource, KeySuffix: r.KeySuffix, Summary: r.Summary, SummaryWithheld: v.SummaryWithheld,
		Error: r.Error, Version: versions[r.ID], CreatedAt: r.CreatedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
	}
	if r.StartedAt != nil && r.FinishedAt != nil {
		ms := r.FinishedAt.Sub(*r.StartedAt).Milliseconds()
		out.DurationMS = &ms
	}
	return out
}

type runSignalJSON struct {
	Kind     string    `json:"kind"`
	Label    string    `json:"label"`
	Detail   string    `json:"detail"`
	Quantity int       `json:"quantity"`
	At       time.Time `json:"at"`
}

type runDetailJSON struct {
	runJSON
	// Transcript is the shared formatter's text (thinking signatures
	// left out). Empty when withheld, pruned or never written.
	Transcript         string          `json:"transcript"`
	TranscriptWithheld bool            `json:"transcript_withheld"`
	Signals            []runSignalJSON `json:"signals"`
}

type versionJSON struct {
	Version      int       `json:"version"`
	At           time.Time `json:"at"`
	By           string    `json:"by"`
	Source       string    `json:"source"`
	Note         string    `json:"note"`
	Summary      string    `json:"summary"`
	RestoredFrom int       `json:"restored_from"`
}

func toVersionJSON(v *ConfigVersion) versionJSON {
	view := versionView(v)
	return versionJSON{
		Version: view.Version, At: view.At, By: view.By, Source: view.Source,
		Note: view.Note, Summary: view.Summary, RestoredFrom: view.RestoredFrom,
	}
}

type versionDetailJSON struct {
	versionJSON
	Config  services.AgentConfig    `json:"config"`
	Changes []services.ConfigChange `json:"changes"`
}

type proposalJSON struct {
	Title string `json:"title"`
	Why   string `json:"why"`
	Field string `json:"field"`
	Value string `json:"value"`
}

type reviewJSON struct {
	ID           string                     `json:"id"`
	Since        time.Time                  `json:"since"`
	Until        time.Time                  `json:"until"`
	CreatedAt    time.Time                  `json:"created_at"`
	Observations string                     `json:"observations"`
	Proposals    []proposalJSON             `json:"proposals"`
	Stats        services.AgentSignalReport `json:"stats"`
}

func toReviewJSON(d *Digest) reviewJSON {
	out := reviewJSON{
		ID: d.ID.String(), Since: d.WindowStart, Until: d.WindowEnd, CreatedAt: d.CreatedAt,
		Observations: d.Observations, Stats: d.Stats, Proposals: make([]proposalJSON, 0, len(d.Proposals)),
	}
	for _, p := range d.Proposals {
		out.Proposals = append(out.Proposals, proposalJSON(p))
	}
	return out
}
