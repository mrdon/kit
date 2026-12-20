package agents

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
)

// runSpend is how a run's subagent calls are charged: into the stretch's
// usage tally, the same one the run's own model calls go into, so what a
// subagent costs counts against the run and the agent's daily budget. A
// stretch's usage is written to agent_runs when it ends, so what is spent
// so far is what the database says plus this tally.
type runSpend struct {
	pool    querier
	tenant  uuid.UUID
	agent   uuid.UUID
	runID   uuid.UUID
	agentNm string
	tz      string
	budget  float64
	used    *usageDelta
	// sub is what the call in progress has cost, until flush writes it to
	// the run and takes it out of used (which the stretch writes at its end).
	sub usageDelta
}

// charge adds one subagent model response to the run's usage.
func (s *runSpend) charge(model string, u anthropic.Usage) {
	s.used.add(s.runID, model, u)
	s.sub.add(s.runID, model, u)
}

// flush records the finished call's usage on the run now. Until then it
// is only in memory, and a crash would lose it; the daily budget sees it
// from here on either way (check counts recorded plus unrecorded).
func (s *runSpend) flush(ctx context.Context) {
	d := s.sub
	s.sub = usageDelta{}
	if d == (usageDelta{}) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err := addRunUsage(ctx, s.pool, s.tenant, s.runID, d); err != nil {
		slog.Error("recording subagent usage", "run_id", s.runID, "error", err)
		return // stays in used, and is written with the stretch's
	}
	s.used.In -= d.In
	s.used.Out -= d.Out
	s.used.CacheRead -= d.CacheRead
	s.used.CacheWrite -= d.CacheWrite
	s.used.CostUSD -= d.CostUSD
}

// check refuses more work once the agent's daily budget is spent.
func (s *runSpend) check(ctx context.Context) error {
	recorded, err := spendSince(ctx, s.pool, s.tenant, s.agent, localMidnight(s.tz, time.Now()))
	if err != nil {
		return err
	}
	spent := recorded + s.used.CostUSD
	if spent >= s.budget {
		return fmt.Errorf("%s has spent $%.2f today, which reaches its daily budget of $%.2f, so no further model calls can be made this run. Finish with what you have (finish_task_run)",
			s.agentNm, spent, s.budget)
	}
	return nil
}
