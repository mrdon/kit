package email

// Whose mailbox a tool call reads. A mailbox is one person's integration,
// so this is decided here, in code, and never by anything a model wrote.

import (
	"errors"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/services"
)

// ErrNoMailboxSubject is returned when a named agent calls a mailbox tool
// outside a run about one person.
var ErrNoMailboxSubject = errors.New("no person's mailbox is open to this run")

// noSubjectMsg is what the agent is told in that case.
const noSubjectMsg = "This tool reads one person's mailbox, so it only works in a run Kit started about that person " +
	"(a schedule that runs once per person). This run is not about anyone, so there is no mailbox it may open."

// MailboxOwner returns whose mailbox c may use. A person uses their own.
// A named agent has no mailbox: it may use only that of the person its
// run is about, and none at all in a run about nobody. The subject comes
// from the run (set by Kit's code when the run was queued), never from a
// tool argument.
func MailboxOwner(c *services.Caller) (uuid.UUID, error) {
	if c == nil {
		return uuid.Nil, ErrNoMailboxSubject
	}
	if !c.AgentUser {
		return c.UserID, nil
	}
	if c.SubjectUserID == nil || *c.SubjectUserID == uuid.Nil {
		return uuid.Nil, ErrNoMailboxSubject
	}
	return *c.SubjectUserID, nil
}
