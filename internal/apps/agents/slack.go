package agents

// How an agent shows up in Slack (docs/agent-swarm.md, section 4): the
// one Kit bot posting under the agent's name and icon, where a run's
// replies go, and the status reactions on the message that asked.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	kitslack "github.com/mrdon/kit/internal/slack"
)

// Status reactions on the message that asked for the work.
const (
	reactionWorking = "eyes"
	reactionDone    = "white_check_mark"
	reactionBlocked = "warning"
)

// slackTimeout bounds the Slack calls made around a run. They are status
// decoration: a slow Slack must not hold a run's bookkeeping.
const slackTimeout = 10 * time.Second

// agentSessionPrefix starts the placeholder thread key of an agent run's
// session until its first post gives it a real Slack thread.
const agentSessionPrefix = "agentrun-"

// asAgent returns the client an agent posts with: the workspace's bot
// under the agent's name and icon.
func asAgent(base *kitslack.Client, a *Agent) *kitslack.Client {
	if base == nil || a == nil {
		return base
	}
	return base.WithPersona(a.Name, a.IconEmoji)
}

// PersonaForCard returns the Slack client an approved tool call should
// post with. When the card was filed by a named agent's run it is base
// under that agent's persona, so a post a person approved still reads as
// coming from the agent that wrote it; for any other card it is base.
func PersonaForCard(ctx context.Context, tenantID, cardID uuid.UUID, base *kitslack.Client) *kitslack.Client {
	if instance == nil || instance.pool == nil || base == nil {
		return base
	}
	var agentID uuid.UUID
	err := instance.pool.QueryRow(ctx, `
		SELECT j.created_by
		FROM app_card_decisions d
		JOIN jobs j ON j.id = d.origin_job_id AND j.tenant_id = d.tenant_id
		WHERE d.tenant_id = $1 AND d.card_id = $2 AND j.job_type = $3`,
		tenantID, cardID, models.JobTypeAgentTask).Scan(&agentID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("looking up the agent behind an approval card", "card_id", cardID, "error", err)
		}
		return base
	}
	a, err := getAgent(ctx, instance.pool, tenantID, agentID)
	if err != nil || a == nil {
		return base
	}
	return asAgent(base, a)
}

// replyTarget is where a run's reply_in_thread posts. An empty Channel
// means nowhere: the run speaks only through the task.
type replyTarget struct {
	Channel  string
	ThreadTS string
}

func (r replyTarget) ok() bool { return r.Channel != "" }

// replyTargetFor picks where a run on t replies: the thread the task was
// asked in; else the first Slack channel set up for the role that owns the
// task, where its first post starts a thread; else nowhere.
func replyTargetFor(ctx context.Context, q querier, t *task.Task) (replyTarget, error) {
	if t.OriginSlackChannel != "" && t.OriginSlackThreadTS != "" {
		return replyTarget{Channel: t.OriginSlackChannel, ThreadTS: t.OriginSlackThreadTS}, nil
	}
	roleID, err := task.ScopeRoleID(ctx, t.TenantID, t.ScopeID)
	if err != nil {
		return replyTarget{}, err
	}
	var channel string
	err = q.QueryRow(ctx, `
		SELECT c.slack_channel_id
		FROM app_slack_channels c
		JOIN app_slack_channel_scopes cs ON cs.channel_id = c.id AND cs.tenant_id = c.tenant_id
		JOIN scopes sc ON sc.id = cs.scope_id AND sc.tenant_id = c.tenant_id
		WHERE c.tenant_id = $1 AND sc.role_id = $2
		ORDER BY c.created_at, c.id
		LIMIT 1`, t.TenantID, roleID).Scan(&channel)
	if errors.Is(err, pgx.ErrNoRows) {
		return replyTarget{}, nil
	}
	if err != nil {
		return replyTarget{}, fmt.Errorf("finding the role's slack channel: %w", err)
	}
	return replyTarget{Channel: channel}, nil
}

// adoptThread makes the thread a run started in its role's channel the
// task's own, so the next run replies there and a reply in it reaches the
// task. Only for a task that had no thread; best effort.
//
// The run's session goes back to its placeholder key afterwards. Left
// bound to the real thread, it would be what Kit's own loop finds when a
// person later writes there, and Kit would answer inside the agent's
// history.
func (a *AgentsApp) adoptThread(ctx context.Context, rc *runCtx) {
	if rc.task == nil || rc.task.OriginSlackThreadTS != "" || rc.session == nil {
		return
	}
	s, err := models.GetSession(ctx, a.pool, rc.tenant.ID, rc.session.ID)
	if err != nil || s == nil || s.SlackThreadTS == "" || strings.HasPrefix(s.SlackThreadTS, agentSessionPrefix) {
		return
	}
	if err := task.Service().AdoptOriginThread(ctx, rc.tenant.ID, rc.task.ID, s.SlackChannelID, s.SlackThreadTS); err != nil {
		slog.Warn("agent run: recording its slack thread", "task_id", rc.task.ID, "error", err)
		return
	}
	placeholder := agentSessionPrefix + rc.run.ID.String()
	if err := models.UpdateSessionThreadTS(ctx, a.pool, rc.tenant.ID, s.ID, placeholder); err != nil {
		slog.Warn("agent run: unbinding its session from slack", "session_id", s.ID, "error", err)
	}
}

// reactor adds and removes status reactions on one message, logging what
// fails: a reaction is never worth failing a run over.
type reactor struct {
	ctx     context.Context
	slack   *kitslack.Client
	channel string
	ts      string
}

func (r *reactor) add(name string) {
	if err := r.slack.AddReaction(r.ctx, r.channel, r.ts, name); err != nil {
		slog.Warn("adding agent status reaction", "reaction", name, "channel", r.channel, "error", err)
	}
}

func (r *reactor) remove(name string) {
	if err := r.slack.RemoveReaction(r.ctx, r.channel, r.ts, name); err != nil {
		slog.Warn("removing agent status reaction", "reaction", name, "channel", r.channel, "error", err)
	}
}

// reactorFor builds a reactor for the message t was asked in, or nil when
// the task has no such message or Slack isn't available.
func (s *AgentService) reactorFor(ctx context.Context, t *task.Task) *reactor {
	if t == nil || t.OriginSlackChannel == "" || t.OriginSlackMessageTS == "" || s.slack == nil {
		return nil
	}
	tenant, err := models.GetTenantByID(ctx, s.pool, t.TenantID)
	if err != nil || tenant == nil {
		return nil
	}
	client, err := s.slack(ctx, tenant)
	if err != nil || client == nil {
		return nil
	}
	return &reactor{ctx: ctx, slack: client, channel: t.OriginSlackChannel, ts: t.OriginSlackMessageTS}
}

// markWorking puts the "working on it" reaction on the message a task was
// asked in, as a run on it starts. A task being worked again loses the
// marks its last run left.
func (s *AgentService) markWorking(ctx context.Context, t *task.Task) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), slackTimeout)
	defer cancel()
	r := s.reactorFor(ctx, t)
	if r == nil {
		return
	}
	r.add(reactionWorking)
	var runs int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_runs WHERE tenant_id = $1 AND task_id = $2`, t.TenantID, t.ID).Scan(&runs)
	if err == nil && runs > 1 {
		r.remove(reactionDone)
		r.remove(reactionBlocked)
	}
}

// reflectOutcome brings the reactions on the message a task was asked in
// into line with where the work stands, after a run on it ended or the
// task changed under it. One message can have asked for several tasks
// ("two posts"), so it is judged across all of them: the working mark
// stays while any is still being worked, the done mark waits for the last,
// and a blocked task shows at once.
func (s *AgentService) reflectOutcome(ctx context.Context, tenantID, taskID uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), slackTimeout)
	defer cancel()
	t, err := task.Service().GetUnscoped(ctx, tenantID, taskID)
	if err != nil {
		return
	}
	r := s.reactorFor(ctx, t)
	if r == nil {
		return
	}
	together, err := task.Service().ByOriginThread(ctx, tenantID, t.OriginSlackChannel, t.OriginSlackThreadTS)
	if err != nil {
		slog.Warn("agent status reactions: loading the request's tasks", "task_id", taskID, "error", err)
		return
	}
	ids := []uuid.UUID{t.ID}
	allClosed, anyDone := task.IsClosed(t.Status), t.Status == "done"
	for i := range together {
		o := &together[i]
		if o.ID == t.ID || o.OriginSlackMessageTS != t.OriginSlackMessageTS {
			continue
		}
		ids = append(ids, o.ID)
		allClosed = allClosed && task.IsClosed(o.Status)
		anyDone = anyDone || o.Status == "done"
	}
	var working bool
	err = s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM agent_runs
			WHERE tenant_id = $1 AND task_id = ANY($2) AND status = ANY($3))`,
		tenantID, ids, liveStatuses).Scan(&working)
	if err != nil {
		slog.Warn("agent status reactions: checking live runs", "task_id", taskID, "error", err)
		return
	}
	if !working {
		r.remove(reactionWorking)
	}
	switch {
	case t.Status == "blocked":
		r.add(reactionBlocked)
	case allClosed && anyDone && !working:
		r.remove(reactionBlocked)
		r.add(reactionDone)
	}
}
