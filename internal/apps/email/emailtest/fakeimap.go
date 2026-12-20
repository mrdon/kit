// Package emailtest is an in-process IMAP server with canned mail, for
// tests of anything that reads a mailbox. Nothing leaves the process: it
// listens on a loopback port and the mailboxes live in memory.
package emailtest

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
)

// Server is one fake mail host.
type Server struct {
	t        testing.TB
	mem      *imapmemserver.Server
	host     string
	port     int
	smtp     *smtpBox
	smtpPort int
}

// NewServer starts a fake IMAP host and stops it when the test ends.
func NewServer(t testing.TB) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for fake imap: %v", err)
	}
	mem := imapmemserver.New()
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}},
		InsecureAuth: true,
		Logger:       quiet{},
	})
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	box, smtpPort := startSMTP(t)
	return &Server{t: t, mem: mem, host: host, port: port, smtp: box, smtpPort: smtpPort}
}

type quiet struct{}

func (quiet) Printf(string, ...any) {}

// Mailbox is one person's account on the fake host.
type Mailbox struct {
	t       testing.TB
	user    *imapmemserver.User
	Address string
}

// Connect gives a Kit user a mailbox on this host and writes the email
// integration row that points at it, as the Integrations page would.
func (s *Server) Connect(ctx context.Context, pool *pgxpool.Pool, enc *crypto.Encryptor, tenantID, userID uuid.UUID, address string) *Mailbox {
	s.t.Helper()
	const password = "fake-imap-password"
	u := imapmemserver.NewUser(address, password)
	for _, folder := range []string{"INBOX", "Sent"} {
		if err := u.Create(folder, nil); err != nil {
			s.t.Fatalf("creating %s: %v", folder, err)
		}
	}
	s.mem.AddUser(u)

	sealed, err := enc.Encrypt(password)
	if err != nil {
		s.t.Fatalf("encrypting mailbox password: %v", err)
	}
	pending, err := models.CreatePendingIntegration(ctx, pool, tenantID, userID, email.Provider, email.AuthType, &userID, time.Hour)
	if err != nil {
		s.t.Fatalf("starting email integration: %v", err)
	}
	cfg := map[string]any{
		"imap_host": s.host, "imap_port": strconv.Itoa(s.port), "imap_security": "none",
		"smtp_host": s.host, "smtp_port": strconv.Itoa(s.smtpPort), "smtp_security": "none",
	}
	if _, err := models.CompletePendingIntegration(ctx, pool, tenantID, pending.ID, &address, &sealed, nil, cfg); err != nil {
		s.t.Fatalf("completing email integration: %v", err)
	}
	return &Mailbox{t: s.t, user: u, Address: address}
}

// Mail is one canned message.
type Mail struct {
	From      string
	Subject   string
	MessageID string // without angle brackets; generated when empty
	Date      time.Time
	Text      string // text/plain body
	HTML      string // text/html body; with Text, sent as alternatives
}

// Deliver puts a message in the inbox and returns its UID.
func (m *Mailbox) Deliver(mail Mail) uint32 { return m.put("INBOX", mail) }

// Sent puts a message in the Sent folder.
func (m *Mailbox) Sent(mail Mail) uint32 { return m.put("Sent", mail) }

func (m *Mailbox) put(folder string, mail Mail) uint32 {
	m.t.Helper()
	raw := mail.raw(m.Address)
	data, err := m.user.Append(folder, &literal{Reader: strings.NewReader(raw), size: int64(len(raw))}, &imap.AppendOptions{Time: mail.Date})
	if err != nil {
		m.t.Fatalf("delivering mail: %v", err)
	}
	return uint32(data.UID)
}

type literal struct {
	io.Reader
	size int64
}

func (l *literal) Size() int64 { return l.size }

// raw renders the message as RFC 822 text.
func (mail Mail) raw(to string) string {
	if mail.Date.IsZero() {
		mail.Date = time.Now()
	}
	if mail.MessageID == "" {
		mail.MessageID = uuid.NewString() + "@fake.test"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s>\r\nMIME-Version: 1.0\r\n",
		mail.From, to, mail.Subject, mail.Date.Format(time.RFC1123Z), mail.MessageID)
	switch {
	case mail.HTML != "" && mail.Text != "":
		const boundary = "kit-fake-boundary"
		fmt.Fprintf(&b, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", boundary)
		fmt.Fprintf(&b, "--%s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n", boundary, mail.Text)
		fmt.Fprintf(&b, "--%s\r\nContent-Type: text/html; charset=utf-8\r\n\r\n%s\r\n--%s--\r\n", boundary, mail.HTML, boundary)
	case mail.HTML != "":
		fmt.Fprintf(&b, "Content-Type: text/html; charset=utf-8\r\n\r\n%s\r\n", mail.HTML)
	default:
		fmt.Fprintf(&b, "Content-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n", mail.Text)
	}
	return b.String()
}
