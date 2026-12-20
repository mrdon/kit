package services

import (
	"context"
	"errors"
)

// ErrAgentRequesterNotAdmin is why an AgentByGrant tool refused a named
// agent's call. The text is shown to the agent and to the people reading
// its run.
var ErrAgentRequesterNotAdmin = errors.New("this tool shows admin-only data (sales, Drive files) and an agent's results are visible " +
	"to the people it works for, so an agent may use it only on a task an admin gave it, never on one a non-admin asked for or on " +
	"a task about one person; ask an admin to assign this work")

// AgentRequesterCheck is installed by the agents app. It reports whether
// the run behind c was asked for by an admin right now (the person who
// created or last assigned its task, or for a trigger-opened task the
// binding's creator), and nil only if so. Unset means no agent run can be
// verified, so every call is refused.
var AgentRequesterCheck func(ctx context.Context, c *Caller) error

// CheckAgentByGrant is the one check behind every AgentByGrant tool.
// AdminOnly is a rule about people; an admin's grant lets a named agent
// past it, but whatever the agent reads then lands in its run's summary,
// comments, replies and role-scope files, which the task's role can read.
// So the grant is honoured only while the work was asked for by an admin.
// Anyone who is not a named agent is not affected: their own AdminOnly
// check stands. The registry calls this before the handler and each
// service method calls it again as defence in depth.
func CheckAgentByGrant(ctx context.Context, c *Caller) error {
	if c == nil || !c.AgentUser {
		return nil
	}
	if AgentRequesterCheck == nil {
		return ErrAgentRequesterNotAdmin
	}
	return AgentRequesterCheck(ctx, c)
}
