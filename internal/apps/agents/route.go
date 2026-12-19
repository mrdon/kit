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
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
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
// open on a live agent's desk: those asked for in the thread, and any a
// run is working right now whose first post started the thread.
func (r *Router) openAgentTasks(ctx context.Context, tenantID uuid.UUID, channel, threadTS string) ([]task.Task, error) {
	all, err := task.Service().ByOriginThread(ctx, tenantID, channel, threadTS)
	if err != nil {
		return nil, err
	}
	started, err := r.tasksOfRunsThatStarted(ctx, tenantID, channel, threadTS, all)
	if err != nil {
		return nil, err
	}
	var out []task.Task
	for _, t := range append(all, started...) {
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

// tasksOfRunsThatStarted returns the tasks of live runs whose session is
// bound to the thread: a run with no thread to reply in starts one in its
// role's channel, and until that run ends and the thread is recorded on
// the task (adoptThread), its session is the only record of whose thread
// it is. known is skipped.
func (r *Router) tasksOfRunsThatStarted(ctx context.Context, tenantID uuid.UUID, channel, threadTS string, known []task.Task) ([]task.Task, error) {
	rows, err := r.svc.pool.Query(ctx, `
		SELECT r.task_id
		FROM agent_runs r
		JOIN sessions s ON s.id = r.session_id AND s.tenant_id = r.tenant_id
		WHERE r.tenant_id = $1 AND s.slack_channel_id = $2 AND s.slack_thread_ts = $3
			AND r.status = ANY($4) AND r.task_id IS NOT NULL`,
		tenantID, channel, threadTS, liveStatuses)
	if err != nil {
		return nil, fmt.Errorf("finding runs by slack thread: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("scanning runs by slack thread: %w", err)
	}
	var out []task.Task
	for _, id := range ids {
		if slices.ContainsFunc(known, func(t task.Task) bool { return t.ID == id }) {
			continue
		}
		t, err := task.Service().GetUnscoped(ctx, tenantID, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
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

// ThreadReply turns a person's reply in an agent's thread into a comment
// on the open work that thread asked for, which wakes the agent through
// the ordinary comment hook. It reports whether the reply was taken; when
// it was not (no open agent work there, or the person can't see it), the
// caller carries on as if the router were not there.
//
// A thread can have asked for several tasks. Code can't tell which one a
// reply is about, so each open one gets the comment, marked as shared.
func (r *Router) ThreadReply(ctx context.Context, tenant *models.Tenant, user *models.User, channel, threadTS, text string) bool {
	text = strings.TrimSpace(text)
	if tenant == nil || user == nil || user.IsAgent || text == "" {
		return false
	}
	tasks, err := r.openAgentTasks(ctx, tenant.ID, channel, threadTS)
	if err != nil || len(tasks) == 0 {
		if err != nil {
			slog.Error("routing a slack thread reply to agents", "tenant_id", tenant.ID, "error", err)
		}
		return false
	}
	c, err := callerFor(ctx, r.svc, tenant, user)
	if err != nil {
		slog.Error("routing a slack thread reply: building caller", "tenant_id", tenant.ID, "error", err)
		return false
	}
	comment := text
	if len(tasks) > 1 {
		comment += fmt.Sprintf("\n\n(Said in the Slack thread this task shares with %d other open task(s); it may be about one of those.)", len(tasks)-1)
	}
	taken := false
	for _, t := range tasks {
		err := task.Service().AddComment(ctx, c, t.ID, comment)
		switch {
		case err == nil:
			taken = true
		case errors.Is(err, services.ErrNotFound):
			// Not in the role that owns this task: not theirs to steer.
		default:
			slog.Error("routing a slack thread reply: commenting", "task_id", t.ID, "error", err)
		}
	}
	return taken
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
