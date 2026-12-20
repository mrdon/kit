package agents

// How an agent shows up in Slack (docs/agent-swarm.md, section 4): the
// one Kit bot posting under the agent's name and icon, where a run's
// replies go, and the status reactions on the message that asked.

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/tools"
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

// agentSessionPrefix starts the thread key of an agent run's session. It
// is never a real Slack thread ts, and never becomes one: a run's session
// is a transcript, not a conversation anyone can write into (runResponder).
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
// asked in (or one an earlier run started for it); else the agent's home
// channel, where its first post starts a thread; else nowhere.
//
// The home channel is the only place an agent posts without being asked
// there, and an admin names it on the agent. Nothing is inferred from the
// task's role: a role's Slack channels are the ones it may search, which
// says nothing about who is in them.
func replyTargetFor(a *Agent, t *task.Task) replyTarget {
	if t.OriginSlackChannel != "" && t.OriginSlackThreadTS != "" {
		return replyTarget{Channel: t.OriginSlackChannel, ThreadTS: t.OriginSlackThreadTS}
	}
	return replyTarget{Channel: a.HomeChannel}
}

// runResponder is where a run's reply_in_thread goes. It exists so that a
// run's session is never keyed to a real Slack thread: the loop's default
// responder does that on a first post, and Kit's own loop finds sessions
// by thread, so a person writing in the agent's thread would be answered
// by Kit inside the agent's history. The thread a first post starts is
// recorded on the task instead, at once, which is also what routes a reply
// there back to the task.
type runResponder struct {
	slack  *kitslack.Client
	tenant uuid.UUID
	taskID uuid.UUID

	mu     sync.Mutex
	target replyTarget
}

// Send posts text in the run's thread, starting one in the home channel
// if there is none yet.
func (r *runResponder) Send(ctx context.Context, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.target.ThreadTS != "" {
		return r.slack.PostMessage(ctx, r.target.Channel, r.target.ThreadTS, text)
	}
	ts, err := r.slack.PostMessageReturningTS(ctx, r.target.Channel, "", text)
	if err != nil {
		return err
	}
	if ts == "" {
		return nil // nothing to thread under; the next post starts again
	}
	r.target.ThreadTS = ts
	if err := task.Service().AdoptOriginThread(ctx, r.tenant, r.taskID, r.target.Channel, ts); err != nil {
		slog.Warn("agent run: recording its slack thread", "task_id", r.taskID, "error", err)
	}
	return nil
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
//
// A task no agent ever touched is left alone: Kit does not decorate
// people's messages for work people did.
func (s *AgentService) reflectOutcome(ctx context.Context, tenantID, taskID uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), slackTimeout)
	defer cancel()
	t, err := task.Service().GetUnscoped(ctx, tenantID, taskID)
	if err != nil {
		return
	}
	if t.OriginSlackChannel == "" || t.OriginSlackMessageTS == "" {
		return
	}
	involved, err := s.agentInvolved(ctx, t)
	if err != nil {
		slog.Warn("agent status reactions: checking for an agent", "task_id", taskID, "error", err)
		return
	}
	if !involved {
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

// agentInvolved reports whether a task is, or ever was, an agent's work:
// it is assigned to an agent now, or an agent has a run on it.
func (s *AgentService) agentInvolved(ctx context.Context, t *task.Task) (bool, error) {
	var involved bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM agent_runs WHERE tenant_id = $1 AND task_id = $2)
		    OR EXISTS (SELECT 1 FROM agent_profiles WHERE tenant_id = $1 AND user_id = $3)`,
		t.TenantID, t.ID, t.AssigneeUserID).Scan(&involved)
	return involved, err
}

// maxDetachedReflects bounds how many status-reaction updates may be in
// flight off the request path. One past the bound is dropped: a reaction
// is decoration, and the next run or close on the task sets it right.
const maxDetachedReflects = 8

// reflectOutcomeDetached is reflectOutcome for a caller inside a person's
// request (closing a task, assigning one, ending a run from the console):
// the Slack calls happen after the request has answered, each bounded by
// slackTimeout.
func (s *AgentService) reflectOutcomeDetached(ctx context.Context, tenantID, taskID uuid.UUID) {
	select {
	case s.reflectSlots <- struct{}{}:
	default:
		slog.Warn("agent status reactions: too many pending, skipping", "task_id", taskID)
		return
	}
	ctx = context.WithoutCancel(ctx)
	s.background.Go(func() {
		defer func() { <-s.reflectSlots }()
		s.reflectOutcome(ctx, tenantID, taskID)
	})
}

// WaitBackground blocks until the detached Slack work started so far has
// finished. Tests use it; so can a graceful shutdown.
func (s *AgentService) WaitBackground() { s.background.Wait() }

// responderFor is how a run's reply_in_thread reaches Slack, or nil when
// the run has nowhere to reply.
func responderFor(slack *kitslack.Client, rc *runCtx, reply replyTarget) tools.Responder {
	if !reply.ok() {
		return nil
	}
	return &runResponder{slack: slack, tenant: rc.tenant.ID, taskID: rc.task.ID, target: reply}
}
