package agents

// Reading signals back: what an agent's runs led to over a window, as
// counts, split by the configuration version in force, with the detail of
// runs that had no subject.

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/services"
)

const (
	// defaultReviewDays is the window a report covers when none is asked for.
	defaultReviewDays = 7
	// maxReviewDays is as far back as a report may look: runs and their
	// signals are kept RunRetention.
	maxReviewDays = 90
	// maxSignalNotes bounds the details a report carries.
	maxSignalNotes = 30
)

// reviewWindow turns a number of days into a window ending now.
func reviewWindow(days int) (time.Time, time.Time) {
	if days < 1 {
		days = defaultReviewDays
	}
	if days > maxReviewDays {
		days = maxReviewDays
	}
	now := time.Now()
	return now.Add(-time.Duration(days) * 24 * time.Hour), now
}

// SignalReports returns what the runs of one agent, or of every live
// agent, led to over the last days. Admin only: it is how agents are
// reviewed. Runs about one person are counted and nothing more.
func (s *AgentService) SignalReports(ctx context.Context, c *services.Caller, agentRef string, days int) ([]services.AgentSignalReport, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	var agents []Agent
	if agentRef != "" {
		a, err := s.resolve(ctx, c.TenantID, agentRef)
		if err != nil {
			return nil, err
		}
		agents = []Agent{*a}
	} else {
		var err error
		if agents, err = listAgents(ctx, s.pool, c.TenantID); err != nil {
			return nil, err
		}
	}
	if err := s.CollectSignals(ctx, c.TenantID); err != nil {
		return nil, err
	}
	since, until := reviewWindow(days)
	out := make([]services.AgentSignalReport, 0, len(agents))
	for i := range agents {
		r, err := s.signalReport(ctx, &agents[i], since, until)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, nil
}

// signalReport builds one agent's report from rows already collected.
func (s *AgentService) signalReport(ctx context.Context, a *Agent, since, until time.Time) (*services.AgentSignalReport, error) {
	r := &services.AgentSignalReport{
		AgentID: a.UserID.String(), AgentName: a.Name, Since: since, Until: until,
		Signals: map[string]int{}, ByVersion: []services.VersionStats{}, Notes: []services.SignalNote{},
	}
	err := s.pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE on_behalf_of IS NOT NULL),
			count(*) FILTER (WHERE status IN ('queued', 'running', 'waiting_decision')),
			COALESCE(sum(cost_usd), 0)::float8
		FROM agent_runs
		WHERE tenant_id = $1 AND agent_user_id = $2 AND created_at >= $3 AND created_at < $4`,
		a.TenantID, a.UserID, since, until).Scan(&r.Runs, &r.SubjectRuns, &r.LiveRuns, &r.CostUSD)
	if err != nil {
		return nil, fmt.Errorf("counting runs for review: %w", err)
	}
	if err := s.signalCounts(ctx, a, since, until, r); err != nil {
		return nil, err
	}
	if err := s.signalsByVersion(ctx, a, since, until, r); err != nil {
		return nil, err
	}
	return r, s.signalNotes(ctx, a, since, until, r)
}

// signalsOfWindow is the FROM and WHERE every report query shares: signals of
// runs created in the window. $1 tenant, $2 agent, $3 since, $4 until.
const signalsOfWindow = ` FROM agent_signals g
	JOIN agent_runs r ON r.id = g.run_id AND r.tenant_id = g.tenant_id
	WHERE g.tenant_id = $1 AND g.agent_user_id = $2 AND r.created_at >= $3 AND r.created_at < $4 `

func (s *AgentService) signalCounts(ctx context.Context, a *Agent, since, until time.Time, r *services.AgentSignalReport) error {
	rows, err := s.pool.Query(ctx, `SELECT g.kind, sum(g.quantity)::int`+signalsOfWindow+`GROUP BY g.kind`,
		a.TenantID, a.UserID, since, until)
	if err != nil {
		return fmt.Errorf("counting signals: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			return fmt.Errorf("scanning signal count: %w", err)
		}
		r.Signals[kind] = n
	}
	return rows.Err()
}

func (s *AgentService) signalsByVersion(ctx context.Context, a *Agent, since, until time.Time, r *services.AgentSignalReport) error {
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(x.version, 0), count(*), COALESCE(sum(x.cost_usd), 0)::float8, COALESCE(sum(x.troubles), 0)::int
		FROM (
			SELECT r.cost_usd, `+versionInForceSQL+` AS version,
				(SELECT COALESCE(sum(g.quantity), 0) FROM agent_signals g
				 WHERE g.tenant_id = r.tenant_id AND g.run_id = r.id AND g.kind = ANY($5)) AS troubles
			FROM agent_runs r
			WHERE r.tenant_id = $1 AND r.agent_user_id = $2 AND r.created_at >= $3 AND r.created_at < $4
		) x GROUP BY 1 ORDER BY 1`,
		a.TenantID, a.UserID, since, until, services.TroubleSignals())
	if err != nil {
		return fmt.Errorf("splitting runs by version: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v services.VersionStats
		if err := rows.Scan(&v.Version, &v.Runs, &v.CostUSD, &v.Troubles); err != nil {
			return fmt.Errorf("scanning version stats: %w", err)
		}
		r.ByVersion = append(r.ByVersion, v)
	}
	return rows.Err()
}

// signalNotes loads the newest details. Signals of runs about a person
// are stored without detail, and the query leaves them out as well.
func (s *AgentService) signalNotes(ctx context.Context, a *Agent, since, until time.Time, r *services.AgentSignalReport) error {
	rows, err := s.pool.Query(ctx, `SELECT g.kind, g.detail, g.occurred_at, g.run_id`+signalsOfWindow+`
		AND g.detail <> '' AND r.on_behalf_of IS NULL
		ORDER BY g.occurred_at DESC LIMIT $5`, a.TenantID, a.UserID, since, until, maxSignalNotes)
	if err != nil {
		return fmt.Errorf("loading signal details: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var n services.SignalNote
		var runID uuid.UUID
		if err := rows.Scan(&n.Kind, &n.Detail, &n.At, &runID); err != nil {
			return fmt.Errorf("scanning signal detail: %w", err)
		}
		n.RunID = runID.String()
		r.Notes = append(r.Notes, n)
	}
	return rows.Err()
}

// RunSignal is one signal of one run, for the run's own page.
type RunSignal struct {
	Kind     string
	Detail   string
	Quantity int
	At       time.Time
}

// runSignals lists a run's signals, oldest first.
func (s *AgentService) runSignals(ctx context.Context, tenantID, runID uuid.UUID) ([]RunSignal, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT kind, detail, quantity, occurred_at FROM agent_signals
		WHERE tenant_id = $1 AND run_id = $2 ORDER BY occurred_at, kind`, tenantID, runID)
	if err != nil {
		return nil, fmt.Errorf("listing run signals: %w", err)
	}
	defer rows.Close()
	out := []RunSignal{}
	for rows.Next() {
		var g RunSignal
		if err := rows.Scan(&g.Kind, &g.Detail, &g.Quantity, &g.At); err != nil {
			return nil, fmt.Errorf("scanning run signal: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// RunSignals lists what one run led to. Admin only: signals are how
// agents are reviewed. The run must be one the caller can open.
func (s *AgentService) RunSignals(ctx context.Context, c *services.Caller, runID uuid.UUID) ([]RunSignal, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	run, err := getRun(ctx, s.pool, c.TenantID, runID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, services.ErrNotFound
	}
	if err := s.CollectSignals(ctx, c.TenantID); err != nil {
		return nil, err
	}
	return s.runSignals(ctx, c.TenantID, runID)
}

// VersionsInForce maps each run to the configuration version its agent
// had when it started. Runs from before the history began are absent.
func (s *AgentService) VersionsInForce(ctx context.Context, tenantID uuid.UUID, runs []Run) map[uuid.UUID]int {
	ids := make([]uuid.UUID, 0, len(runs))
	for i := range runs {
		ids = append(ids, runs[i].ID)
	}
	out, err := versionsInForce(ctx, s.pool, tenantID, ids)
	if err != nil {
		return map[uuid.UUID]int{}
	}
	return out
}
