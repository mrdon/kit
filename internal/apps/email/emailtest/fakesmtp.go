package emailtest

// The fake host's outgoing side: a plain SMTP listener that accepts any
// login and keeps what it was sent, so a test can read the message that an
// approved send_email put on the wire.

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"io"
	"net"
	"net/mail"
	"strings"
	"sync"
	"testing"
)

// Sent is one message the fake host received.
type Sent struct {
	// Login is the username the connection authenticated as, i.e. whose
	// account sent it.
	Login      string
	Envelope   string // MAIL FROM
	Recipients []string
	Header     mail.Header
	Raw        string
}

type smtpBox struct {
	mu   sync.Mutex
	sent []Sent
}

func startSMTP(t testing.TB) (*smtpBox, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for fake smtp: %v", err)
	}
	box := &smtpBox{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go box.serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return box, ln.Addr().(*net.TCPAddr).Port
}

func (b *smtpBox) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
	say("220 fake ESMTP")
	var cur Sent
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			say("250-fake")
			say("250 AUTH PLAIN")
		case strings.HasPrefix(cmd, "HELO"):
			say("250 fake")
		case strings.HasPrefix(cmd, "AUTH"):
			cur.Login = authUser(strings.Fields(strings.TrimSpace(line)))
			say("235 ok")
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			cur.Envelope = strings.TrimSpace(line[len("MAIL FROM:"):])
			cur.Recipients = nil
			say("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			cur.Recipients = append(cur.Recipients, strings.TrimSpace(line[len("RCPT TO:"):]))
			say("250 ok")
		case cmd == "DATA":
			say("354 go ahead")
			raw := readData(r)
			cur.Raw = raw
			if m, err := mail.ReadMessage(strings.NewReader(raw)); err == nil {
				cur.Header = m.Header
			}
			b.mu.Lock()
			b.sent = append(b.sent, cur)
			b.mu.Unlock()
			say("250 queued")
		case cmd == "RSET" || cmd == "NOOP":
			say("250 ok")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

// authUser reads the username out of "AUTH PLAIN <base64>" (or "AUTH PLAIN"
// followed by a separate line, which this fake does not support).
func authUser(fields []string) string {
	if len(fields) < 3 {
		return ""
	}
	return plainUser(fields[2])
}

func readData(r *bufio.Reader) string {
	var buf bytes.Buffer
	for {
		line, err := r.ReadString('\n')
		if err != nil || line == ".\r\n" || line == ".\n" {
			return buf.String()
		}
		buf.WriteString(strings.TrimPrefix(line, "."))
	}
}

// Sent returns every message the host has received, oldest first.
func (s *Server) Sent() []Sent {
	s.smtp.mu.Lock()
	defer s.smtp.mu.Unlock()
	return append([]Sent(nil), s.smtp.sent...)
}

func plainUser(b64 string) string {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return ""
	}
	parts := strings.Split(string(raw), "\x00") // authzid, authcid, password
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}
