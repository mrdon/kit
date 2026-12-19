package internal

import (
	"context"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/models"
	kitslack "github.com/mrdon/kit/internal/slack"
)

// AgentRouter is how named agents get a look at a Slack message before
// Kit's own loop does (docs/agent-swarm.md, section 5). The agents app
// implements it; it is an interface here so this package doesn't import
// that one.
type AgentRouter interface {
	// OwnsThread reports whether a thread has open agent work in it.
	OwnsThread(ctx context.Context, tenantID uuid.UUID, channel, threadTS string) bool
	// OwnsSession reports whether a session is an agent run's transcript,
	// which Kit's own loop must never continue.
	OwnsSession(ctx context.Context, tenantID, sessionID uuid.UUID) bool
	// ThreadReply offers a reply in a thread to the agents working there,
	// and reports whether they took it (as a comment on their task). It
	// is given the author's Slack id, not a user: it must not create one.
	ThreadReply(ctx context.Context, tenant *models.Tenant, slackUserID, channel, threadTS, messageTS, text string) bool
	// Direct narrows a run to a handoff when its message is addressed to
	// an agent by name, and returns the context to make the run under.
	Direct(ctx context.Context, in *agent.RunInput) (context.Context, bool)
}

// slackFor builds the Slack client for a tenant: SlackFor when set (tests
// point it at a stand-in), otherwise the tenant's own bot token.
func (a *App) slackFor(tenant *models.Tenant) (*kitslack.Client, error) {
	if a.SlackFor != nil {
		return a.SlackFor(tenant)
	}
	botToken, err := a.Encryptor.Decrypt(tenant.BotToken)
	if err != nil {
		return nil, err
	}
	return kitslack.NewClient(botToken), nil
}

// mentionsSomeone reports whether a message @-mentions a Slack user.
func mentionsSomeone(text string) bool { return strings.Contains(text, "<@") }

// agentsOwnThread reports whether a channel thread reply that Kit would
// otherwise ignore (nobody mentioned Kit, and Kit didn't start the
// thread) should be processed because agents have open work there.
//
// A reply that mentions someone is left alone: if it mentions Kit, the
// app_mention event for the same message brings it in, and handling this
// copy too would answer it twice; if it mentions a person, it is theirs.
func (a *App) agentsOwnThread(ctx context.Context, tenantID uuid.UUID, msg *kitslack.MessageEvent) bool {
	if a.Agents == nil || msg.ThreadTS == "" || mentionsSomeone(msg.Text) {
		return false
	}
	return a.Agents.OwnsThread(ctx, tenantID, msg.Channel, msg.ThreadTS)
}

// replyForAgents hands a plain reply in a thread to the agents working
// there, and reports whether they took it. Only a message event qualifies:
// an app_mention is someone talking to Kit.
func (a *App) replyForAgents(ctx context.Context, tenant *models.Tenant, eventType string, evt *slackEvent) bool {
	if a.Agents == nil || eventType != "message" || evt.ThreadTS == evt.TriggerTS || mentionsSomeone(evt.Text) {
		return false
	}
	if !a.Agents.ThreadReply(ctx, tenant, evt.SlackUserID, evt.Channel, evt.ThreadTS, evt.TriggerTS, evt.Text) {
		return false
	}
	slog.Info("slack thread reply routed to agent tasks", "tenant_id", tenant.ID)
	return true
}

// agentRunSession reports whether a session is an agent run's transcript
// rather than a conversation with Kit.
func (a *App) agentRunSession(ctx context.Context, s *models.Session) bool {
	return a.Agents != nil && s != nil && a.Agents.OwnsSession(ctx, s.TenantID, s.ID)
}

// directToAgent narrows in to a handoff when the message is addressed to
// an agent by name, and returns the context to run under.
func (a *App) directToAgent(ctx context.Context, in *agent.RunInput) context.Context {
	if a.Agents == nil {
		return ctx
	}
	direct, ok := a.Agents.Direct(ctx, in)
	if !ok {
		return ctx
	}
	slog.Info("slack message addressed to an agent by name", "tenant_id", in.Tenant.ID, "user_id", in.User.ID)
	return direct
}
