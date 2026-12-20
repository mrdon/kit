package email

// How a send_email call becomes an approval card. For a named agent working
// as a person (a delegated run) the card goes to that person alone, and a
// task that is a reply to a message threads the send under it; both are
// decided here, in code, from the run and its task, never from the model.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/delegations"
	"github.com/mrdon/kit/internal/tools"
)

// ReplyTo is the message a routed task is a reply to, as stored on the task.
type ReplyTo struct {
	MessageID, From, Subject string
}

// CleanMessageID accepts a Message-ID only in its plain form (one token in
// angle brackets), so nothing else can ride into a header.
func CleanMessageID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) < 3 || len(id) > 300 || id[0] != '<' || id[len(id)-1] != '>' || strings.ContainsAny(id, " \t\r\n,;") {
		return ""
	}
	for _, r := range id {
		if r < 0x21 || r == 0x7f {
			return ""
		}
	}
	return id
}

// CleanLine is a stored sender or subject: one line, invisible characters
// stripped, clipped.
func CleanLine(s string) string { return oneLine(s) }

// quoted shows another person's words on a card: one line, in quotes, with
// anything that could read as markup or a link escaped.
func quoted(s string) string {
	q := strconv.Quote(capRunes(oneLine(s), 120))
	q = strings.NewReplacer("<", `\u003c`, ">", `\u003e`, "[", `\u005b`, "]", `\u005d`, "`", `\u0060`, "*", `\u002a`, "_", `\u005f`).Replace(q)
	return q
}

// replyFor loads what the run's task says it is a reply to.
func replyFor(ctx context.Context, pool *pgxpool.Pool, ec *tools.ExecContext) (ReplyTo, error) {
	var r ReplyTo
	if ec.RunTaskID == nil || ec.Tenant == nil {
		return r, nil
	}
	var id, from, subject *string
	err := pool.QueryRow(ctx, `
		SELECT reply_message_id, reply_from, reply_subject FROM app_tasks WHERE tenant_id = $1 AND id = $2`,
		ec.Tenant.ID, *ec.RunTaskID).Scan(&id, &from, &subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, fmt.Errorf("reading the task's reply details: %w", err)
	}
	if id != nil {
		r.MessageID = CleanMessageID(*id)
	}
	if from != nil {
		r.From = *from
	}
	if subject != nil {
		r.Subject = *subject
	}
	return r, nil
}

// sendEmailGatePrepare builds the card for one send_email call.
func sendEmailGatePrepare(a *App) func(*tools.ExecContext, json.RawMessage) (tools.GatePlan, error) {
	return func(ec *tools.ExecContext, input json.RawMessage) (tools.GatePlan, error) {
		plan := tools.GatePlan{Preview: sendEmailGatePreview(ec, input)}
		if ec.User == nil || !ec.User.IsAgent || ec.SubjectUserID == nil || ec.Tenant == nil {
			return plan, nil
		}
		subject := *ec.SubjectUserID
		ok, err := delegations.Has(ec.Ctx, a.pool, ec.Tenant.ID, subject, ec.User.ID, delegations.MailSend)
		if err != nil {
			return plan, err
		}
		if !ok {
			return plan, errors.New("you may not send email as this person: they have not given you the mail.send permission")
		}
		// The person's own card: not the task's role, not admins.
		plan.Preview.UserScopes = append(plan.Preview.UserScopes, subject)
		r, err := replyFor(ec.Ctx, a.pool, ec)
		if err != nil {
			return plan, err
		}
		if r.MessageID == "" {
			return plan, nil
		}
		var args SendArgs
		if err := json.Unmarshal(input, &args); err != nil {
			return plan, nil //nolint:nilerr // a malformed call is the handler's to refuse
		}
		args.InReplyTo, args.References = threadUnder(r.MessageID, args)
		if plan.Args, err = json.Marshal(args); err != nil {
			return plan, fmt.Errorf("encoding the send: %w", err)
		}
		plan.Preview.Body = fmt.Sprintf("Reply to %s, re: %s", quoted(r.From), quoted(r.Subject))
		return plan, nil
	}
}

// threadUnder fills in-reply-to and references from the stored Message-ID
// when the model left them empty; what the model did set is kept.
func threadUnder(messageID string, args SendArgs) (string, stringList) {
	inReplyTo, refs := args.InReplyTo, args.References
	if strings.TrimSpace(inReplyTo) == "" {
		inReplyTo = messageID
	}
	if len(refs) == 0 {
		refs = stringList{messageID}
	}
	return inReplyTo, refs
}

// ReviseSend is how an edit of a send_email card is taken: the new draft
// replaces the old, the threading the card was built with stays unless the
// edit sets its own, and the card's title is written again from the new
// arguments, so what is approved is what the card shows.
func ReviseSend(oldArgs, newArgs json.RawMessage) (json.RawMessage, string, error) {
	var next, prev SendArgs
	if err := json.Unmarshal(newArgs, &next); err != nil {
		return nil, "", fmt.Errorf("reading the revised email: %w", err)
	}
	_ = json.Unmarshal(oldArgs, &prev)
	if len(next.To) == 0 {
		return nil, "", errors.New("an email needs a recipient")
	}
	if strings.TrimSpace(next.InReplyTo) == "" {
		next.InReplyTo = prev.InReplyTo
	}
	if len(next.References) == 0 {
		next.References = prev.References
	}
	out, err := json.Marshal(next)
	if err != nil {
		return nil, "", fmt.Errorf("encoding the revised email: %w", err)
	}
	return out, sendEmailGatePreview(nil, out).Title, nil
}
