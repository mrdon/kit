package agents

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
)

func TestIsInfraError_OnlyOutagesAreInfrastructure(t *testing.T) {
	infra := map[string]error{
		"cancelled":   context.Canceled,
		"deadline":    fmt.Errorf("calling: %w", context.DeadlineExceeded),
		"500":         &anthropic.APIError{StatusCode: 500},
		"overloaded":  fmt.Errorf("agent: %w", &anthropic.APIError{StatusCode: 529}),
		"rate limit":  &anthropic.APIError{StatusCode: 429},
		"bad key":     &anthropic.APIError{StatusCode: 401},
		"key refused": &anthropic.KeyRejectedError{API: &anthropic.APIError{StatusCode: 401}},
		"transport":   &url.Error{Op: "Post", URL: "https://api.anthropic.com", Err: io.ErrUnexpectedEOF},
	}
	for name, err := range infra {
		if !isInfraError(err) {
			t.Errorf("%s: %v should be infrastructure", name, err)
		}
	}
	failures := map[string]error{
		"nil":          nil,
		"400":          &anthropic.APIError{StatusCode: 400, Body: "invalid_request_error"},
		"wrapped 400":  fmt.Errorf("agent: %w", &anthropic.APIError{StatusCode: 400}),
		"413":          &anthropic.APIError{StatusCode: 413},
		"tool error":   errors.New("tool search_memories: boom"),
		"plain string": errors.New("something"),
	}
	for name, err := range failures {
		if isInfraError(err) {
			t.Errorf("%s: %v should count as a failure", name, err)
		}
	}
}

// A message that makes the Messages API answer 400 every time used to be
// "infrastructure" for ever, so the mailbox never moved. It now counts as
// a failure of the batch: halved, then the one message passed over.
func TestTriage_ADeterministic400PassesTheMessageOver(t *testing.T) {
	m := newMailWorld(t)
	box := m.mailbox(m.maya, "maya@gravity.test")
	m.on()
	m.triage()
	box.Deliver(emailtest.Mail{From: "dana@acme.test", Subject: "BAD-01-END", Text: "x"})
	m.behave()
	m.llm.refuse = func(anthropic.Request) (int, string) { return 400, "" }
	for range 3 {
		m.triage()
	}
	m.llm.refuse = nil
	before := len(m.llm.calls())
	m.triage()
	if got := len(m.llm.calls()) - before; got != 0 {
		t.Fatalf("after three 400s the message was shown again (%d model calls)", got)
	}
	found := false
	for _, c := range m.briefings() {
		found = found || strings.Contains(c.Title, "not triaged") || strings.Contains(c.Title, "skipped")
	}
	if !found {
		t.Fatalf("nobody was told the message was passed over: %+v", m.briefings())
	}
}

// An outage-looking failure that never ends is counted as a failure
// after twelve runs in a row.
func TestTriage_InfraOutcomesOnOneBatchAreCapped(t *testing.T) {
	m := newMailWorld(t)
	box := m.mailbox(m.maya, "maya@gravity.test")
	m.on()
	m.triage()
	box.Deliver(emailtest.Mail{From: "dana@acme.test", Subject: "CAP-01-END", Text: "x"})
	m.behave()
	m.llm.refuse = func(anthropic.Request) (int, string) { return 503, "" }
	state := func() (failures, infra int) {
		if err := m.pool.QueryRow(m.ctx, `SELECT failures, infra_runs FROM app_task_triage_mailboxes WHERE tenant_id = $1 AND user_id = $2`,
			m.tenant.ID, m.maya.UserID).Scan(&failures, &infra); err != nil {
			t.Fatal(err)
		}
		return failures, infra
	}
	for i := 1; i <= 12; i++ {
		m.triage()
		if f, n := state(); f != 0 || n != i {
			t.Fatalf("after %d outage runs: failures=%d infra=%d, want 0 and %d", i, f, n, i)
		}
	}
	m.triage()
	if f, n := state(); f != 1 || n != 0 {
		t.Fatalf("the 13th outage run: failures=%d infra=%d, want it counted as a failure (1, 0)", f, n)
	}
}

// A Message-ID is the sender's to choose. A mail that arrives first with
// the ID of a later, real one must not make the real one be skipped; a
// true second copy (same sender, same date) is still a duplicate.
func TestTriage_AReusedMessageIDFromAnotherSenderIsNotADuplicate(t *testing.T) {
	m := newMailWorld(t)
	box := m.mailbox(m.maya, "maya@gravity.test")
	m.on()
	m.triage()
	sent := time.Now().Add(-time.Hour).Truncate(time.Second)
	box.Deliver(emailtest.Mail{From: "evil@spoof.test", Subject: "SPOOF-ONE", MessageID: "invoice-77@acme.test", Date: sent.Add(-time.Minute), Text: "x"})
	real := emailtest.Mail{From: "Dana <dana@acme.test>", Subject: "REAL-ONE", MessageID: "invoice-77@acme.test", Date: sent, Text: "pay it"}
	box.Deliver(real)
	m.routeScripts(scriptFor{"SPOOF-ONE", []anthropic.Response{finishOnly("2 read")}})
	m.triage()
	if got := len(m.callsMentioning("REAL-ONE")); got == 0 {
		t.Fatal("the real message was skipped because a spoofed one had its Message-ID")
	}
	// The real message again (same sender spelled differently, same date).
	real.From = "DANA@acme.test"
	box.Deliver(real)
	calls := len(m.llm.calls())
	m.triage()
	if n := len(m.llm.calls()) - calls; n != 0 {
		t.Errorf("a true duplicate made %d model call(s)", n)
	}
}
