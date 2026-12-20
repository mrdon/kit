package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mrdon/kit/internal/models"
)

// runConfig reads the run's stored tool policy and config. A job that lost
// its policy is an error: an agent never runs unrestricted.
func runConfig(rc *runCtx) (*models.Policy, runJobConfig, error) {
	var cfg runJobConfig
	policy, err := models.ParseConfigPolicy(rc.job.Config)
	if err != nil {
		return nil, cfg, fmt.Errorf("parsing run policy: %w", err)
	}
	if policy == nil || policy.AllowedTools == nil {
		return nil, cfg, errors.New("run has no tool policy")
	}
	if err := json.Unmarshal(rc.job.Config, &cfg); err != nil {
		return nil, cfg, fmt.Errorf("parsing run config: %w", err)
	}
	return policy, cfg, nil
}

// guardRun applies the code-owned limits to a run's policy: the mail guard
// (every external tool gated, a banner on its cards) and the subject guard,
// and says who its approval cards go to: the team that owns the task, or,
// in a run a person delegated to, that person alone (nil).
func (a *AgentsApp) guardRun(ctx context.Context, rc *runCtx, policy *models.Policy, roleName string) (string, *models.Policy, []string, error) {
	banner, policy, err := a.mailGuard(ctx, rc, policy)
	if err != nil {
		return "", nil, nil, err
	}
	policy, delegated, err := a.subjectToolGuard(ctx, rc, policy)
	if err != nil {
		return "", nil, nil, err
	}
	if delegated {
		return banner, policy, nil, nil
	}
	return banner, policy, gateRoles(roleName), nil
}
