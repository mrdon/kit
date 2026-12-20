package agents

// The review tools: what an agent's runs led to, how its configuration
// changed, the last stored review, and putting an old version back. All
// admin only (the service checks), and on both surfaces through callTool.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/services"
)

const (
	toolSignals       = "get_agent_signals"
	toolConfigHistory = "get_config_history"
	toolRestoreConfig = "restore_agent_config"
	toolAgentReview   = "get_agent_review"
)

const noteDesc = "Optional: why, in a line. Kept with the change in the agent's configuration history."

// notedTools are the tools whose change is recorded as a configuration
// version, and so take a note.
var notedTools = []string{
	"update_agent", "grant_agent_tool", "revoke_agent_tool", "set_agent_roles",
	toolScheduleAgent, toolUpdateSchedule, toolRestoreConfig,
}

func init() {
	agentTools = append(agentTools, reviewTools...)
	for i := range agentTools {
		if !slices.Contains(notedTools, agentTools[i].Name) {
			continue
		}
		if props, ok := agentTools[i].Schema["properties"].(map[string]any); ok {
			props["note"] = services.Field("string", noteDesc)
		}
	}
}

var reviewTools = []services.ToolMeta{
	{
		Name: toolSignals,
		Description: "What an agent's runs led to over the last days, as counts: how runs ended (finished, blocked, handed on, failed, " +
			"stopped at the turn limit, skipped for budget), tool calls that failed, what people did with the approval cards and drafts it filed " +
			"(approved, declined, edited first, left to expire), and what happened to its tasks afterwards (cancelled with a reason, reopened, taken back). " +
			"Split by configuration version, so a change can be compared with what came before. Runs about one person are counted and nothing more. " +
			"Omit agent for every agent. Start here when reviewing an agent.",
		Schema: services.Props(map[string]any{
			"agent": services.Field("string", "One agent's name or UUID. Omit for all of them."),
			"days":  services.Field("integer", "How many days back to look (default 7, max 90)."),
		}),
		AdminOnly: true,
	},
	{
		Name: toolConfigHistory,
		Description: "An agent's configuration history: every change to its charter, model, limits, roles, tools and schedules, with who made it, " +
			"when, from where and their note. Give a version to see exactly what it changed (the charter as a line diff) and the configuration it left.",
		Schema: services.PropsReq(map[string]any{
			"agent":   services.Field("string", agentRefDesc),
			"version": services.Field("integer", "One version to show in full. Omit for the list."),
		}, "agent"),
		AdminOnly: true,
	},
	{
		Name: toolRestoreConfig,
		Description: "Put an agent's configuration back to an earlier version: charter, model, limits, home channel, roles, tools and schedules. " +
			"It is recorded as a new version, and checked like any edit (a tool that can no longer be granted or a role that is gone refuses it). " +
			"It never switches the agent on or off and never resumes a schedule: a schedule it has to re-create comes back paused.",
		Schema: services.PropsReq(map[string]any{
			"agent":   services.Field("string", agentRefDesc),
			"version": services.Field("integer", "The version to go back to, from get_config_history."),
		}, "agent", "version"),
		AdminOnly: true,
	},
	{
		Name: toolAgentReview,
		Description: "The latest weekly review Kit wrote of an agent: its observations and the changes it proposed. " +
			"Proposals are suggestions only; nothing is applied until an admin makes the edit.",
		Schema: services.PropsReq(map[string]any{
			"agent": services.Field("string", agentRefDesc),
		}, "agent"),
		AdminOnly: true,
	},
}

// reviewTool dispatches the tools above.
func (s *AgentService) reviewTool(ctx context.Context, c *services.Caller, name string, args toolArgs) (string, error) {
	switch name {
	case toolSignals:
		reports, err := s.SignalReports(ctx, c, args.str("agent"), args.intOr("days", 0))
		if err != nil {
			return "", err
		}
		return services.FormatReviewDigest(reports), nil
	case toolConfigHistory:
		return s.toolConfigHistory(ctx, c, args)
	case toolRestoreConfig:
		return s.toolRestore(ctx, c, args)
	case toolAgentReview:
		return s.toolReview(ctx, c, args)
	}
	return "", fmt.Errorf("unknown agents tool: %s", name)
}

func (s *AgentService) toolConfigHistory(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	if n := args.intPtr("version"); n != nil {
		a, v, changes, err := s.GetVersion(ctx, c, args.str("agent"), *n)
		if err != nil {
			return "", err
		}
		return services.FormatConfigVersion(a.Name, versionView(v), v.Config, changes), nil
	}
	a, versions, err := s.ListVersions(ctx, c, args.str("agent"))
	if err != nil {
		return "", err
	}
	views := make([]services.AgentVersionView, 0, len(versions))
	for i := range versions {
		views = append(views, versionView(&versions[i]))
	}
	return services.FormatConfigHistory(a.Name, views), nil
}

func (s *AgentService) toolRestore(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	n := args.intPtr("version")
	if n == nil {
		return "", errors.New("version is required (see get_config_history)")
	}
	res, err := s.Restore(ctx, c, args.str("agent"), *n)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if res.Version == nil {
		fmt.Fprintf(&b, "%s already matches v%d; nothing was changed.", res.Agent.Name, *n)
	} else {
		fmt.Fprintf(&b, "Restored %s to v%d, recorded as v%d: %s.", res.Agent.Name, *n, res.Version.Version, res.Version.Summary)
	}
	for _, note := range res.Notes {
		b.WriteString("\n" + note)
	}
	return b.String(), nil
}

func (s *AgentService) toolReview(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	a, err := s.resolveForAdmin(ctx, c, args.str("agent"))
	if err != nil {
		return "", err
	}
	d, err := s.Review(ctx, c, a.UserID.String(), nil)
	if err != nil {
		return "", err
	}
	if d == nil {
		return fmt.Sprintf("Kit has not reviewed %s yet. Reviews are written weekly for agents with at least %d finished runs since the last one. "+
			"get_agent_signals shows the counts a review is written from.", a.Name, digestMinRuns), nil
	}
	return services.FormatStoredReview(reviewView(d)), nil
}

func reviewView(d *Digest) services.AgentReviewView {
	v := services.AgentReviewView{
		ID: d.ID.String(), AgentName: d.AgentName, Since: d.WindowStart, Until: d.WindowEnd,
		Stats: d.Stats, Observations: d.Observations, CreatedAt: d.CreatedAt,
	}
	for _, p := range d.Proposals {
		v.Proposals = append(v.Proposals, services.ReviewProposal{Title: p.Title, Why: p.Why, Field: p.Field, Value: p.Value})
	}
	return v
}

// parseTaskID reads an optional task id argument.
func parseTaskID(ref string) (*uuid.UUID, error) {
	if ref == "" {
		return nil, nil //nolint:nilnil // no filter
	}
	id, err := uuid.Parse(ref)
	if err != nil {
		return nil, errors.New("task_id must be a UUID")
	}
	return &id, nil
}
