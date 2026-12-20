package agents

// Where a binding starts reading a person's mailbox, and what a mailbox
// that will not open does to the poll.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
)

func (m *mailWorld) countBriefings(titlePart string) int {
	n := 0
	for _, c := range m.briefings() {
		if strings.Contains(c.Title, titlePart) {
			n++
		}
	}
	return n
}

// The first poll of a person who never used the old email intake starts at
// the end of their mailbox: no history, and nothing after that is skipped.
func TestMailTrigger_FirstPollWithoutOldIntakeStartsAtTheEnd(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	deliverN(box, 3) // history
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	if len(m.runs()) != 0 || m.boxState(b, m.maya).LastUID != 3 {
		t.Fatalf("the first poll read history: %d runs, place %+v", len(m.runs()), m.boxState(b, m.maya))
	}
	box.Deliver(emailtest.Mail{From: "a@x.test", Subject: "NEWMAIL", Text: "x"})
	m.routeScripts(scriptFor{"NEWMAIL", []anthropic.Response{finishOnly("read")}})
	m.pollMail()
	if got := m.callsMentioning("NEWMAIL"); len(got) != 1 || strings.Contains(requestText(t, got[0]), "BATCH-") {
		t.Errorf("mail after the first poll: %d call(s), or history was shown with it", len(got))
	}
}

// A person who used the old intake starts where it stopped, whenever they
// first opt in: the mail it had not read is read, the mail it had is not,
// and the old table is only read.
func TestMailTrigger_FirstPollStartsWhereTheOldIntakeStopped(t *testing.T) {
	m := newTriggerMail(t)
	box := m.connect(m.maya, "maya@gravity.test")
	for i := range 3 {
		box.Deliver(emailtest.Mail{From: "old@x.test", Subject: fmt.Sprintf("ALREADY%d", i), Date: ago(time.Duration(72-i) * time.Hour), Text: "old"})
	}
	mark := ago(24 * time.Hour)
	if _, err := m.pool.Exec(m.ctx, `
		INSERT INTO app_task_email_intake (tenant_id, user_id, enabled, last_scanned_at) VALUES ($1, $2, false, $3)`,
		m.tenant.ID, m.maya.UserID, mark); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		box.Deliver(emailtest.Mail{From: "new@x.test", Subject: fmt.Sprintf("UNSEEN%d", i), Date: ago(time.Duration(3-i) * time.Hour), Text: "new"})
	}
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.routeScripts(scriptFor{"UNSEEN0", []anthropic.Response{finishOnly("2 read")}})
	m.pollMail()
	got := m.callsMentioning("UNSEEN0")
	if len(got) != 1 || !strings.Contains(requestText(t, got[0]), "UNSEEN1") || strings.Contains(requestText(t, got[0]), "ALREADY0") {
		t.Fatalf("the first run should be shown exactly the two messages the old intake had not seen: %d call(s)", len(got))
	}
	var scanned *time.Time
	if err := m.pool.QueryRow(m.ctx, `SELECT last_scanned_at FROM app_task_email_intake WHERE tenant_id = $1 AND user_id = $2`,
		m.tenant.ID, m.maya.UserID).Scan(&scanned); err != nil || scanned == nil || !scanned.Equal(mark) {
		t.Errorf("the old intake row was written: %v (%v)", scanned, err)
	}
	// A second binding they opt in to starts at the end of the mailbox.
	m.agent("Second Triage", mailTools...)
	second := m.bindMail("Second Triage")
	m.optIn(m.maya, second, true)
	calls := len(m.llm.calls())
	m.pollMail()
	if n := len(m.llm.calls()) - calls; n != 0 || m.boxState(second, m.maya).LastUID != m.boxState(b, m.maya).LastUID {
		t.Errorf("a second binding replayed mail: %d model calls, places %+v vs %+v", n, m.boxState(second, m.maya), m.boxState(b, m.maya))
	}
}

// A mailbox that will not open is tried three times and then only now
// and then, and never holds back another person's mail.
func TestMailTrigger_AMailboxThatWillNotOpenIsLeftAloneForAWhile(t *testing.T) {
	m := newTriggerMail(t)
	pat := m.person("Pat Kitchen", "kitchen")
	mayaBox := m.connect(m.maya, "maya@gravity.test")
	m.connect(pat, "pat@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.optIn(pat, b, true)
	m.pollMail()
	m.behave()
	port := func(p string) {
		t.Helper()
		if _, err := m.pool.Exec(m.ctx,
			`UPDATE integrations SET config = jsonb_set(config, '{imap_port}', to_jsonb($3::text)) WHERE tenant_id = $1 AND user_id = $2`,
			m.tenant.ID, pat.UserID, p); err != nil {
			t.Fatal(err)
		}
	}
	good := ""
	if err := m.pool.QueryRow(m.ctx, `SELECT config->>'imap_port' FROM integrations WHERE tenant_id = $1 AND user_id = $2`, m.tenant.ID, pat.UserID).Scan(&good); err != nil {
		t.Fatal(err)
	}
	port("1")
	for i := range 6 {
		mayaBox.Deliver(emailtest.Mail{From: "a@x.test", Subject: "HEALTHY-" + string(rune('0'+i)), Text: "x"})
		_ = m.poll("email.new_mail") // Pat's mailbox is reported; Maya's is read regardless
		m.drain()
	}
	if st := m.boxState(b, pat); st.Fetch != 3 {
		t.Errorf("Pat's mailbox was tried %d times while failing, want 3 and then a pause", st.Fetch)
	}
	if got := len(m.callsMentioning("HEALTHY-5")); got != 1 {
		t.Errorf("Maya's healthy mailbox was read %d times on the last poll, want 1", got)
	}
	// Once the pause is over it is tried again, and when it opens its
	// backoff is forgotten.
	port(good)
	if _, err := m.pool.Exec(m.ctx, `UPDATE app_task_triage_mailboxes SET fetch_failed_at = now() - interval '2 hours' WHERE tenant_id = $1 AND user_id = $2`,
		m.tenant.ID, pat.UserID); err != nil {
		t.Fatal(err)
	}
	m.pollMail()
	if st := m.boxState(b, pat); st.Fetch != 0 || !st.Found {
		t.Errorf("after the mailbox opened its place = %+v, want the backoff cleared", st)
	}
}
