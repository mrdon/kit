package email

// Reading a mailbox by UID, for a caller that keeps its own place in it.
// SearchSince works from dates and returns the newest N, so a mailbox that
// took in more than N messages between two reads loses the older ones.
// These work from the UID after the last one read and return the oldest
// N, so nothing is skipped however many arrived.

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/crypto"
)

// SnippetMax bounds the excerpt of each message in a batch.
const SnippetMax = 300

// Mail is one message of a batch: its envelope and a short excerpt of
// what its reader would see, hidden text already removed.
type Mail struct {
	UID       uint32
	MessageID string
	From      string
	Subject   string
	Date      time.Time
	Snippet   string
}

// Batch is the oldest unread-by-us messages in a folder.
type Batch struct {
	// UIDValidity changes when the server renumbers the folder; UIDs from
	// before a change mean nothing after it.
	UIDValidity uint32
	Mails       []Mail // oldest first
	// More is true when messages beyond this batch are waiting.
	More bool
}

// FetchAfterUID returns up to limit messages with a UID above afterUID,
// oldest first. ErrNotConfigured when the user has no mailbox.
func FetchAfterUID(ctx context.Context, pool *pgxpool.Pool, enc *crypto.Encryptor, tenantID, userID uuid.UUID, folder string, afterUID uint32, limit int) (*Batch, error) {
	acct, err := LoadAccount(ctx, pool, enc, tenantID, userID)
	if err != nil {
		return nil, err
	}
	c, err := openIMAP(ctx, acct)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Logout().Wait() }()
	sel, err := c.Select(folder, nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("selecting %s: %w", folder, err)
	}
	out := &Batch{UIDValidity: sel.UIDValidity}

	var after imap.UIDSet
	after.AddRange(imap.UID(afterUID+1), 0) // 0 is "*", the last message
	found, err := c.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{after}}, nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("imap search: %w", err)
	}
	// "N:*" always matches the last message, even when its UID is below
	// N, so the lower bound is applied again here.
	var uids []imap.UID
	for _, u := range found.AllUIDs() {
		if uint32(u) > afterUID {
			uids = append(uids, u)
		}
	}
	if len(uids) == 0 {
		return out, nil
	}
	slices.Sort(uids)
	if len(uids) > limit {
		uids, out.More = uids[:limit], true
	}
	var set imap.UIDSet
	set.AddNum(uids...)
	body := &imap.FetchItemBodySection{Peek: true}
	msgs, err := c.Fetch(set, &imap.FetchOptions{
		UID: true, Envelope: true, BodySection: []*imap.FetchItemBodySection{body},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("imap fetch: %w", err)
	}
	for _, m := range msgs {
		mail := Mail{UID: uint32(m.UID), Snippet: capRunes(collapseSpaces(visibleText(m.FindBodySection(body))), SnippetMax)}
		if m.Envelope != nil {
			mail.MessageID = m.Envelope.MessageID
			mail.From = oneLine(addressListString(m.Envelope.From))
			mail.Subject = oneLine(m.Envelope.Subject)
			mail.Date = m.Envelope.Date
		}
		out.Mails = append(out.Mails, mail)
	}
	slices.SortFunc(out.Mails, func(a, b Mail) int { return int(a.UID) - int(b.UID) })
	return out, nil
}

// StartingUID answers "where do I start reading this folder so that I
// pick up exactly the mail dated after since?" It returns the UID just
// before the first such message, or the folder's last UID when there is
// none or since is zero (start from now, replay nothing).
func StartingUID(ctx context.Context, pool *pgxpool.Pool, enc *crypto.Encryptor, tenantID, userID uuid.UUID, folder string, since time.Time) (uidValidity, lastUID uint32, err error) {
	acct, err := LoadAccount(ctx, pool, enc, tenantID, userID)
	if err != nil {
		return 0, 0, err
	}
	c, err := openIMAP(ctx, acct)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = c.Logout().Wait() }()
	sel, err := c.Select(folder, nil).Wait()
	if err != nil {
		return 0, 0, fmt.Errorf("selecting %s: %w", folder, err)
	}
	all, err := c.UIDSearch(&imap.SearchCriteria{}, nil).Wait()
	if err != nil {
		return 0, 0, fmt.Errorf("imap search: %w", err)
	}
	var top uint32
	for _, u := range all.AllUIDs() {
		top = max(top, uint32(u))
	}
	if sel.UIDNext > 0 {
		top = max(top, uint32(sel.UIDNext)-1)
	}
	if since.IsZero() {
		return sel.UIDValidity, top, nil
	}
	// SINCE works in whole days, so the exact cut is made on the dates.
	recent, err := c.UIDSearch(&imap.SearchCriteria{Since: since}, nil).Wait()
	if err != nil {
		return 0, 0, fmt.Errorf("imap search since: %w", err)
	}
	uids := recent.AllUIDs()
	if len(uids) == 0 {
		return sel.UIDValidity, top, nil
	}
	var set imap.UIDSet
	set.AddNum(uids...)
	msgs, err := c.Fetch(set, &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		return 0, 0, fmt.Errorf("imap fetch envelopes: %w", err)
	}
	first := top + 1
	for _, m := range msgs {
		// An undated message is treated as new, as the legacy scan does.
		isNew := m.Envelope == nil || m.Envelope.Date.IsZero() || m.Envelope.Date.After(since)
		if isNew && uint32(m.UID) < first {
			first = uint32(m.UID)
		}
	}
	return sel.UIDValidity, first - 1, nil
}

// oneLine keeps a header value on one line, with nothing invisible in it,
// so it cannot be mistaken for the start of something else where it is
// shown.
func oneLine(s string) string {
	return capRunes(collapseSpaces(StripInvisible(s)), 200)
}

func capRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
