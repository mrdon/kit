package agents

// Slack messages that are for an agent rather than for Kit
// (docs/agent-swarm.md, section 5). The Slack event handler asks the
// router before it runs Kit's own loop:
//
//   - A reply in a thread where an agent has open work becomes a comment
//     on that work, which wakes the agent. No model is called to decide
//     that.
//   - A message that starts with an agent's name ("Copywriter, two posts
//     for Friday") skips Kit choosing who should do it: Kit's loop runs
//     with only the handoff tool, pinned to that agent, to split the
//     request into tasks.

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
)

// Router is the agents app's hand in Slack message dispatch. It satisfies
// internal.AgentRouter; the zero value is unusable, get one from
// NewRouter.
type Router struct{ svc *AgentService }

// NewRouter returns the router for the running agents app, or nil before
// the app is initialised.
func NewRouter() *Router {
	if instance == nil || instance.svc == nil {
		return nil
	}
	return &Router{svc: instance.svc}
}

// openAgentTasks returns the tasks behind a Slack thread that are still
// open on a live agent's desk: those asked for in the thread, and those a
// run started the thread for (its first post records the thread on the
// task).
func (r *Router) openAgentTasks(ctx context.Context, tenantID uuid.UUID, channel, threadTS string) ([]task.Task, error) {
	all, err := task.Service().ByOriginThread(ctx, tenantID, channel, threadTS)
	if err != nil {
		return nil, err
	}
	var out []task.Task
	for _, t := range all {
		if task.IsClosed(t.Status) || t.AssigneeUserID == nil {
			continue
		}
		a, err := getAgent(ctx, r.svc.pool, tenantID, *t.AssigneeUserID)
		if err != nil {
			return nil, err
		}
		if a != nil && a.DeletedAt == nil {
			out = append(out, t)
		}
	}
	return out, nil
}

// OwnsThread reports whether a Slack thread has open agent work in it, so
// a reply there is worth looking at even though nobody mentioned Kit.
func (r *Router) OwnsThread(ctx context.Context, tenantID uuid.UUID, channel, threadTS string) bool {
	tasks, err := r.openAgentTasks(ctx, tenantID, channel, threadTS)
	if err != nil {
		slog.Error("checking a slack thread for agent work", "tenant_id", tenantID, "error", err)
		return false
	}
	return len(tasks) > 0
}

// OwnsSession reports whether a session is an agent run's transcript.
// Such a session is never a conversation with Kit: Kit's own loop must
// not continue it, whoever writes in whatever thread.
func (r *Router) OwnsSession(ctx context.Context, tenantID, sessionID uuid.UUID) bool {
	var owned bool
	err := r.svc.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM agent_runs WHERE tenant_id = $1 AND session_id = $2)`,
		tenantID, sessionID).Scan(&owned)
	if err != nil {
		slog.Error("checking whether a session is an agent run's", "session_id", sessionID, "error", err)
		return true // when unsure, keep Kit out of it
	}
	return owned
}

const (
	// maxReplyTasks bounds how many tasks one Slack reply can comment on
	// and so how many runs it can start.
	maxReplyTasks = 3
	// reactionTaken goes on a reply that became a task comment, so its
	// author can see it landed.
	reactionTaken = "inbox_tray"
)

// replyTargets picks which of a thread's open agent tasks a reply is for.
// Code can't read the reply, so it goes only where its meaning is not in
// doubt: to the tasks an agent is blocked on, waiting for an answer; or,
// when nothing is blocked, to the one open task if there is exactly one.
// Several tasks being worked and none waiting means the reply could be
// about any of them or none ("thanks!"), and it is nobody's.
func replyTargets(open []task.Task) []task.Task {
	var blocked []task.Task
	for _, t := range open {
		if t.Status == "blocked" {
			blocked = append(blocked, t)
		}
	}
	switch {
	case len(blocked) > maxReplyTasks:
		return blocked[:maxReplyTasks]
	case len(blocked) > 0:
		return blocked
	case len(open) == 1:
		return open
	}
	return nil
}

// ThreadReply turns a person's reply in a thread with open agent work
// into a comment on that work, which wakes the agent through the ordinary
// comment hook. No model is asked where the reply should go
// (replyTargets). It reports whether the reply was taken.
//
// Nothing is written, and no users row is made, for someone who could not
// have commented by hand: the author must already be a user Kit knows, in
// the role that owns the task, and a full member of the workspace (not a
// guest, and not external through Slack Connect).
func (r *Router) ThreadReply(ctx context.Context, tenant *models.Tenant, slackUserID, channel, threadTS, messageTS, text string) bool {
	text = strings.TrimSpace(text)
	if tenant == nil || slackUserID == "" || text == "" {
		return false
	}
	open, err := r.openAgentTasks(ctx, tenant.ID, channel, threadTS)
	if err != nil {
		slog.Error("routing a slack thread reply to agents", "tenant_id", tenant.ID, "error", err)
		return false
	}
	targets := replyTargets(open)
	if len(targets) == 0 {
		return false
	}
	c := r.replier(ctx, tenant, slackUserID)
	if c == nil {
		return false
	}
	targets = slices.DeleteFunc(targets, func(t task.Task) bool {
		return !task.Service().CanComment(ctx, c, t.ID)
	})
	if len(targets) == 0 {
		return false
	}
	client := r.fullMember(ctx, tenant, slackUserID)
	if client == nil {
		return false
	}
	taken := false
	for _, t := range targets {
		err := task.Service().AddCommentVia(ctx, c, t.ID, text, task.SlackSource(channel, messageTS))
		if err != nil {
			slog.Error("routing a slack thread reply: commenting", "task_id", t.ID, "error", err)
			continue
		}
		taken = true
	}
	if taken && messageTS != "" {
		if err := client.AddReaction(ctx, channel, messageTS, reactionTaken); err != nil {
			slog.Warn("marking a slack reply as taken", "channel", channel, "error", err)
		}
	}
	return taken
}

// replier returns the caller behind a Slack user Kit already knows, or
// nil. It never creates the user: writing in a thread is not signing up.
func (r *Router) replier(ctx context.Context, tenant *models.Tenant, slackUserID string) *services.Caller {
	user, err := models.GetUserBySlackID(ctx, r.svc.pool, tenant.ID, slackUserID)
	if err != nil || user == nil || user.IsAgent {
		return nil
	}
	c, err := callerFor(ctx, r.svc, tenant, user)
	if err != nil {
		slog.Error("routing a slack thread reply: building caller", "tenant_id", tenant.ID, "error", err)
		return nil
	}
	return c
}

// fullMember asks Slack whether the author is a regular member of the
// workspace and returns the client to react with, or nil when they are a
// guest, external, a bot, or Slack would not say. A role held in Kit is
// not enough for someone the workspace itself keeps at arm's length.
func (r *Router) fullMember(ctx context.Context, tenant *models.Tenant, slackUserID string) *kitslack.Client {
	if r.svc.slack == nil {
		return nil
	}
	client, err := r.svc.slack(ctx, tenant)
	if err != nil || client == nil {
		return nil
	}
	info, err := client.GetUserInfo(ctx, slackUserID)
	if err != nil {
		slog.Warn("routing a slack thread reply: looking up its author", "tenant_id", tenant.ID, "error", err)
		return nil
	}
	if !info.FullMember() {
		return nil
	}
	return client
}

// leadingMentions matches Slack user mentions at the start of a message,
// which is how a channel message reaches Kit at all.
var leadingMentions = regexp.MustCompile(`^(\s*<@[A-Z0-9]+>)+[\s,:]*`)

// directTools are all Kit's loop gets for a message addressed to an
// agent: hand it off, or ask what was meant.
var directTools = []string{toolHandoff, toolReplyInThread}

// Direct checks whether the message in starts with the name of an agent
// its sender may use, followed by a comma or colon. If so it narrows in to
// the handoff: the loop gets only the handoff and reply tools, ends on
// either, runs on the small model, and is told who the work is for. The
// returned context pins the handoff to that agent, so the run must be made
// under it.
//
// The model still runs once, because splitting "two posts" into two tasks
// is not something code can do; what is skipped is Kit's whole tool
// catalog and the choice of agent.
func (r *Router) Direct(ctx context.Context, in *agent.RunInput) (context.Context, bool) {
	if in == nil || in.Tenant == nil || in.User == nil || in.User.IsAgent {
		return ctx, false
	}
	text := leadingMentions.ReplaceAllString(in.UserText, "")
	if !strings.ContainsAny(text, ",:") {
		return ctx, false // no name prefix; skip the lookups
	}
	c, err := callerFor(ctx, r.svc, in.Tenant, in.User)
	if err != nil {
		return ctx, false
	}
	usable, err := r.svc.usableAgents(ctx, c)
	if err != nil {
		slog.Error("checking a slack message for an agent's name", "tenant_id", in.Tenant.ID, "error", err)
		return ctx, false
	}
	a, rest := addressed(usable, text)
	if a == nil {
		return ctx, false
	}
	in.UserText = rest
	in.SystemSuffix = mustRender("system_direct_handoff.tmpl", map[string]any{
		"Name": a.Name, "About": charterLine(a.Description),
	})
	in.OnlyTools = slices.Clone(directTools)
	in.TerminalOnly = slices.Clone(directTools)
	in.Model = anthropic.ModelHaiku()
	return withDirectAgent(ctx, a.UserID), true
}

// addressed finds the agent whose name text starts with, followed by a
// comma or colon, and returns it with the rest of the message. Longer
// names are tried first so "Promo Writer" isn't taken for "Promo".
func addressed(usable []usableAgent, text string) (*usableAgent, string) {
	byLength := slices.Clone(usable)
	slices.SortFunc(byLength, func(a, b usableAgent) int { return len(b.Name) - len(a.Name) })
	for i := range byLength {
		name := byLength[i].Name
		if len(text) <= len(name) || !strings.EqualFold(text[:len(name)], name) {
			continue
		}
		if sep := text[len(name)]; sep != ',' && sep != ':' {
			continue
		}
		rest := strings.TrimSpace(text[len(name)+1:])
		if rest == "" {
			continue
		}
		return &byLength[i], rest
	}
	return nil, ""
}

// callerFor builds the caller a Slack user acts as.
func callerFor(ctx context.Context, s *AgentService, tenant *models.Tenant, user *models.User) (*services.Caller, error) {
	cr, err := s.roles.ResolveCallerRoles(ctx, tenant, user.ID)
	if err != nil {
		return nil, fmt.Errorf("resolving roles: %w", err)
	}
	return services.NewUserCaller(tenant, user, cr), nil
}
