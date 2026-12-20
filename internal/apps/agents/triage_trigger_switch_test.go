package agents

// email.new_mail beside the built-in intake: switching either way replays
// nothing and loses nothing, per person.

import (
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
)

func TestMailTrigger_LegacyIntakeRunsUntilAPersonOptsInAndAgainOnceTheyOptOut(t *testing.T) {
	m := newTriggerMail(t)
	noUnstamped := llmkeystest.WatchUnstamped(t)
	m.primaryRole(m.maya, roleMarketing)
	box := m.mailbox(m.maya, "maya@gravity.test") // built-in intake on
	b := m.bindMail(mailAgentName)

	// A binding nobody has opted in to leaves the built-in intake alone.
	box.Deliver(emailtest.Mail{From: "a@x.test", Subject: "LEGACYMAIL one", Date: ago(5 * time.Hour), Text: "first"})
	m.routeScripts(
		scriptFor{"LEGACYMAIL", []anthropic.Response{say("Nothing to do.")}},
		scriptFor{"TRIAGEMAIL", []anthropic.Response{
			callTool("create_task", map[string]any{"title": "Answer the triage mail", "source_email_uid": 2}),
			finishOnly("1 read, 1 task"),
		}},
		scriptFor{"AFTERMAIL", []anthropic.Response{say("Done.")}},
		scriptFor{"FINALMAIL", []anthropic.Response{finishOnly("read")}},
	)
	m.pollMail()
	if len(m.runs()) != 0 {
		t.Fatal("a binding nobody opted in to read a mailbox")
	}
	m.legacySweep()
	legacy := m.callsMentioning("LEGACYMAIL")
	if len(legacy) != 1 || !strings.Contains(requestText(t, legacy[0]), "Received emails to review") {
		t.Fatalf("with nobody opted in the legacy intake should have read the mail: %d call(s)", len(legacy))
	}
	mark := m.intake(m.maya).LastScannedAt
	if mark == nil {
		t.Fatal("the legacy intake did not move its watermark")
	}

	// Opted in: the built-in intake stands down for her, and the trigger
	// starts where it left off, not at the beginning.
	m.optIn(m.maya, b, true)
	box.Deliver(emailtest.Mail{From: "b@x.test", Subject: "TRIAGEMAIL two", Date: ago(3 * time.Hour), Text: "second"})
	m.intakeDue()
	stamp := m.intake(m.maya).LastRunAt
	calls := len(m.llm.calls())
	m.legacySweep()
	if n := len(m.llm.calls()) - calls; n != 0 {
		t.Fatalf("with her opted in the legacy intake made %d model call(s)", n)
	}
	if in := m.intake(m.maya); !sameTime(in.LastRunAt, stamp) || !sameTime(in.LastScannedAt, mark) || in.ClaimedAt != nil {
		t.Fatalf("with her opted in the legacy sweep touched her intake row: %+v", in)
	}
	m.pollMail()
	got := m.callsMentioning("TRIAGEMAIL")
	if len(got) != 2 {
		t.Fatalf("the triage run made %d model calls about the new mail, want 2", len(got))
	}
	for _, req := range got {
		if strings.Contains(requestText(t, req), "LEGACYMAIL") {
			t.Fatal("opting in replayed mail the legacy intake had already read")
		}
	}
	moved := m.intake(m.maya).LastScannedAt
	if moved == nil || !moved.After(*mark) {
		t.Fatalf("the trigger did not carry the legacy watermark forward: %v -> %v", mark, moved)
	}
	calls = len(m.llm.calls())
	m.legacySweep()
	m.pollMail()
	if n := len(m.llm.calls()) - calls; n != 0 {
		t.Fatalf("nothing new arrived, yet %d model call(s) were made", n)
	}

	// Opted out again: the legacy intake picks up from where the trigger
	// got to, and one email does not become two tasks.
	m.optIn(m.maya, b, false)
	box.Deliver(emailtest.Mail{From: "c@x.test", Subject: "AFTERMAIL three", Date: ago(time.Hour), Text: "third"})
	m.legacySweep()
	after := m.callsMentioning("AFTERMAIL three")
	if len(after) != 1 {
		t.Fatalf("with her opted out the legacy intake made %d call(s) about new mail, want 1", len(after))
	}
	if text := requestText(t, after[0]); strings.Contains(text, "TRIAGEMAIL") || strings.Contains(text, "LEGACYMAIL") {
		t.Fatal("going back to the legacy intake replayed mail that was already handled")
	}
	made := 0
	for _, tk := range m.tasks() {
		if !strings.HasPrefix(tk.Title, "Triage new mail") { // the batch's own task
			made++
		}
	}
	if made != 1 {
		t.Fatalf("one email became %d tasks across the two paths", made)
	}

	// Opted in again: the trigger does not go back over what legacy read.
	m.optIn(m.maya, b, true)
	box.Deliver(emailtest.Mail{From: "d@x.test", Subject: "FINALMAIL four", Date: ago(10 * time.Minute), Text: "fourth"})
	calls = len(m.llm.calls())
	m.pollMail()
	final := m.llm.calls()[calls:]
	if len(final) != 1 {
		t.Fatalf("after opting in again %d model call(s) were made, want 1 for the new mail only", len(final))
	}
	if text := requestText(t, final[0]); strings.Contains(text, "AFTERMAIL") || strings.Contains(text, "TRIAGEMAIL") {
		t.Fatal("opting in again replayed mail the legacy intake read meanwhile")
	}
	noUnstamped()
}

// The switch is one person's: a colleague who has not opted in keeps the
// built-in intake while another's mailbox is read by the trigger.
func TestMailTrigger_TheSwitchIsPerPerson(t *testing.T) {
	m := newTriggerMail(t)
	pat := m.person("Pat Kitchen", "kitchen")
	m.primaryRole(m.maya, roleMarketing)
	m.primaryRole(pat, "kitchen")
	mayaBox, patBox := m.mailbox(m.maya, "maya@gravity.test"), m.mailbox(pat, "pat@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	mayaBox.Deliver(emailtest.Mail{From: "a@x.test", Subject: "MAYAMAIL", Text: "x"})
	patBox.Deliver(emailtest.Mail{From: "a@x.test", Subject: "PATMAIL", Text: "x"})
	m.routeScripts(
		scriptFor{"MAYAMAIL", []anthropic.Response{finishOnly("read")}},
		scriptFor{"PATMAIL", []anthropic.Response{say("Nothing to do.")}},
	)
	m.legacySweep()
	m.pollMail()
	if got := m.callsMentioning("PATMAIL"); len(got) != 1 || !strings.Contains(requestText(t, got[0]), "Received emails to review") {
		t.Errorf("Pat, who did not opt in, should be read by the legacy intake: %d call(s)", len(got))
	}
	if got := m.callsMentioning("MAYAMAIL"); len(got) != 1 || strings.Contains(requestText(t, got[0]), "Received emails to review") {
		t.Errorf("Maya, who opted in, should be read by the trigger only: %d call(s)", len(got))
	}
}

// A binding that is refused does not hold the built-in intake back from
// a mailbox nobody is reading.
func TestMailTrigger_ARefusedBindingHandsTheMailboxBack(t *testing.T) {
	m := newTriggerMail(t)
	box := m.mailbox(m.maya, "maya@gravity.test")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	off := false
	if _, err := m.svc.Update(m.ctx, m.admin, mailAgentName, UpdateInput{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	m.pollMail() // marks the binding refused
	box.Deliver(emailtest.Mail{From: "a@x.test", Subject: "HANDEDBACK", Text: "x"})
	m.routeScripts(scriptFor{"HANDEDBACK", []anthropic.Response{say("Nothing to do.")}})
	m.legacySweep()
	if len(m.callsMentioning("HANDEDBACK")) != 1 {
		t.Error("nobody read the mailbox while the binding was refused")
	}
}

// The oldest working binding owns the watermark handoff: when it is
// refused, the next one levels the watermark, so switching to the
// built-in intake still replays nothing.
func TestMailTrigger_TheNextBindingOwnsTheHandoffWhenTheFirstIsRefused(t *testing.T) {
	m := newTriggerMail(t)
	m.agent("Second Triage", mailTools...)
	box := m.mailbox(m.maya, "maya@gravity.test")
	one, two := m.bindMail(mailAgentName), m.bindMail("Second Triage")
	m.optIn(m.maya, one, true)
	m.optIn(m.maya, two, true)
	m.pollMail()
	off := false
	if _, err := m.svc.Update(m.ctx, m.admin, mailAgentName, UpdateInput{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	m.pollMail() // the first is refused
	box.Deliver(emailtest.Mail{From: "a@x.test", Subject: "HANDOFFMAIL", Date: ago(2 * time.Hour), Text: "x"})
	m.behave()
	m.pollMail()
	if len(m.mailTasks(two)) != 1 || len(m.mailTasks(one)) != 0 {
		t.Fatalf("tasks: %d on the second binding, %d on the refused first", len(m.mailTasks(two)), len(m.mailTasks(one)))
	}
	if mark := m.intake(m.maya).LastScannedAt; mark == nil {
		t.Error("the working binding did not carry the watermark forward")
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
