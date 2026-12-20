package agents

// Runs on a task built from an email (task.FromMail). A routed task's
// fields were written by a stranger, then summarised by a model, so the
// agent that gets it may be steered. It may hold tools that leave Kit, and
// is not refused them; instead nothing leaves without a person's approval
// and the approver is told where the request came from.

import (
	"context"
	"fmt"
	"slices"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// mailGuard returns the banner for the approval cards of a run on a
// from-mail task, and its policy hardened: every tool the run may call
// that leaves Kit, or that Kit cannot classify, is forced through a card,
// whatever the stored policy says. It is worked out at each stretch from
// the task itself, so a policy written earlier cannot lift it. A task not
// from mail returns the policy unchanged and no banner.
func (a *AgentsApp) mailGuard(ctx context.Context, rc *runCtx, policy *models.Policy) (string, *models.Policy, error) {
	if rc.task == nil || !rc.task.FromMail {
		return "", policy, nil
	}
	who := "someone"
	if rc.task.FromMailUserID != nil {
		if u, err := models.GetUserByID(ctx, a.pool, rc.tenant.ID, *rc.task.FromMailUserID); err != nil {
			return "", nil, fmt.Errorf("loading the mail's owner: %w", err)
		} else if u != nil && u.DisplayName != nil && *u.DisplayName != "" {
			who = *u.DisplayName
		}
	}
	return mailBanner(who), forceGateOutbound(policy), nil
}

// mailBanner is the line at the top of each approval card.
func mailBanner(person string) string {
	return "Built from an email to " + person + " \u2014 check the details before approving."
}

// forceGateOutbound copies the policy with every allowed tool that is
// external, or has no known effect, in ForceGate. Tools every run holds
// (alwaysTools) and Kit-internal ones are left as they were.
func forceGateOutbound(p *models.Policy) *models.Policy {
	out := *p
	out.ForceGate = slices.Clone(p.ForceGate)
	if p.AllowedTools != nil {
		for _, name := range *p.AllowedTools {
			if slices.Contains(alwaysTools, name) || slices.Contains(out.ForceGate, name) {
				continue
			}
			if effect, ok := ToolEffect(name); !ok || effect == services.EffectExternal {
				out.ForceGate = append(out.ForceGate, name)
			}
		}
	}
	slices.Sort(out.ForceGate)
	return &out
}
