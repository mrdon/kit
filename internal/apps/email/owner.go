package email

// Whose mailbox a tool call reads, and whether it may send from it. A
// mailbox is one person's integration, so this is decided here, in code,
// and never by anything a model wrote.

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/delegations"
	"github.com/mrdon/kit/internal/services"
)

// Access is what a call needs from a mailbox.
type Access int

const (
	// Read opens the mailbox to search and read.
	Read Access = iota
	// Send also lets a message go from it.
	Send
)

// triggerEmailNewMail is the mail intake trigger kind (task.TriggerEmailNewMail,
// which this package cannot import).
const triggerEmailNewMail = "email.new_mail"

// ErrNoMailboxSubject is returned when a named agent calls a mailbox tool
// outside a run about one person, or one that person has not opened to it.
var ErrNoMailboxSubject = errors.New("no person's mailbox is open to this run")

// noSubjectMsg is what the agent is told in that case.
const noSubjectMsg = "This tool reads one person's mailbox, so it only works in a run about that person that they have opened to you: " +
	"mail intake they switched on, or a permission they gave you (mail.read to read, mail.send to send). " +
	"This run has no mailbox it may open."

// MailboxOwner returns whose mailbox c may use. A person uses their own. A
// named agent has no mailbox of its own: only that of the person its run is
// about (set by Kit's code when the run was queued, never by a tool
// argument), and only when that person opened it: the agent holds mail.read
// from them (mail.send to send), or, to read, the run came from their own
// opted-in mail intake. In a run about nobody, no mailbox at all.
func MailboxOwner(ctx context.Context, pool *pgxpool.Pool, c *services.Caller, need Access) (uuid.UUID, error) {
	if c == nil {
		return uuid.Nil, ErrNoMailboxSubject
	}
	if !c.AgentUser {
		return c.UserID, nil
	}
	if c.SubjectUserID == nil || *c.SubjectUserID == uuid.Nil || pool == nil {
		return uuid.Nil, ErrNoMailboxSubject
	}
	subject := *c.SubjectUserID
	perm := delegations.MailRead
	if need == Send {
		perm = delegations.MailSend
	}
	ok, err := delegations.Has(ctx, pool, c.TenantID, subject, c.UserID, perm)
	if err != nil {
		return uuid.Nil, err
	}
	if !ok && need == Read {
		if ok, err = ownIntakeRun(ctx, pool, c, subject); err != nil {
			return uuid.Nil, err
		}
	}
	if !ok {
		return uuid.Nil, ErrNoMailboxSubject
	}
	return subject, nil
}

// ownIntakeRun reports whether the run is on a task a mail intake binding
// opened for this person, who still has that binding switched on.
func ownIntakeRun(ctx context.Context, pool *pgxpool.Pool, c *services.Caller, subject uuid.UUID) (bool, error) {
	if c.RunTaskID == nil {
		return false, nil
	}
	var ok bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM app_tasks t
			JOIN trigger_bindings b ON b.tenant_id = t.tenant_id AND b.id = t.trigger_binding_id
			JOIN trigger_optins o ON o.tenant_id = b.tenant_id AND o.binding_id = b.id AND o.user_id = t.on_behalf_of
			WHERE t.tenant_id = $1 AND t.id = $2 AND t.on_behalf_of = $3
			  AND b.kind = $4 AND b.agent_user_id = $5 AND o.enabled)`,
		c.TenantID, *c.RunTaskID, subject, triggerEmailNewMail, c.UserID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("checking the run's mail intake: %w", err)
	}
	return ok, nil
}
