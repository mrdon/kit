package agents

// What an agent has cost, day by day, against its daily budget.

import (
	"context"
	"fmt"
	"time"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// DaySpend is one local day of an agent's runs.
type DaySpend struct {
	Day     string // YYYY-MM-DD in the workspace's timezone
	CostUSD float64
	Runs    int
	// Skipped counts the runs refused that day because the budget was spent.
	Skipped int
}

// Spend is an agent's spend over the last days.
type Spend struct {
	DailyBudgetUSD float64
	Timezone       string
	TodayUSD       float64
	Days           []DaySpend // oldest first, every day present
}

const maxSpendDays = 90

// Spend returns an agent's cost per day, in the workspace's timezone (the
// same day the budget is counted over). Admin only.
func (s *AgentService) Spend(ctx context.Context, c *services.Caller, ref string, days int) (*Spend, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	if days < 1 || days > maxSpendDays {
		days = 14
	}
	tenant, err := models.GetTenantByID(ctx, s.pool, c.TenantID)
	if err != nil || tenant == nil {
		return nil, fmt.Errorf("loading tenant: %w", err)
	}
	now := time.Now()
	today := localMidnight(tenant.Timezone, now)
	first := today.AddDate(0, 0, -(days - 1))
	loc := today.Location()
	rows, err := s.pool.Query(ctx, `
		SELECT to_char(created_at AT TIME ZONE $4, 'YYYY-MM-DD') AS day,
			COALESCE(sum(cost_usd), 0)::float8,
			count(*) FILTER (WHERE status NOT IN ('skipped_budget', 'skipped_runs')),
			count(*) FILTER (WHERE status = 'skipped_budget')
		FROM agent_runs
		WHERE tenant_id = $1 AND agent_user_id = $2 AND created_at >= $3
		GROUP BY 1`, c.TenantID, a.UserID, first, loc.String())
	if err != nil {
		return nil, fmt.Errorf("totalling spend by day: %w", err)
	}
	defer rows.Close()
	byDay := map[string]DaySpend{}
	for rows.Next() {
		var d DaySpend
		if err := rows.Scan(&d.Day, &d.CostUSD, &d.Runs, &d.Skipped); err != nil {
			return nil, fmt.Errorf("scanning spend: %w", err)
		}
		byDay[d.Day] = d
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := &Spend{DailyBudgetUSD: a.DailyBudgetUSD, Timezone: loc.String(), Days: make([]DaySpend, 0, days)}
	for i := range days {
		key := first.AddDate(0, 0, i).Format("2006-01-02")
		d := byDay[key]
		d.Day = key
		out.Days = append(out.Days, d)
	}
	out.TodayUSD = out.Days[len(out.Days)-1].CostUSD
	return out, nil
}
