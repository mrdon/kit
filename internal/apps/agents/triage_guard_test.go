package agents

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
)

// When the server renumbers a mailbox, triage starts again from the mail
// since its last read, not from the end of the folder, and the tasks it
// makes from then on are keyed by the numbering as well as the UID.
func TestTriage_ARenumberedMailboxLosesNoMail(t *testing.T) {
	m := newMailWorld(t)
	box := m.mailbox(m.maya, "maya@gravity.test")
	m.primaryRole(m.maya, roleMarketing)
	m.on()
	m.triage()
	box.Deliver(emailtest.Mail{From: "a@x.test", Subject: "BEFOREMAIL", Date: ago(49 * time.Hour), Text: "x"})
	m.routeScripts(scriptFor{"BEFOREMAIL", []anthropic.Response{finishOnly("read")}})
	m.triage()

	uid := box.Deliver(emailtest.Mail{From: "b@x.test", Subject: "SINCEMAIL", Text: "x"})
	// As if the server had renumbered: what Kit holds no longer matches.
	if _, err := m.pool.Exec(m.ctx,
		`UPDATE app_task_triage_mailboxes SET uid_validity = uid_validity + 1 WHERE tenant_id = $1 AND user_id = $2`,
		m.tenant.ID, m.maya.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pool.Exec(m.ctx,
		`UPDATE app_task_triage_mail SET uid_validity = uid_validity + 1 WHERE tenant_id = $1 AND user_id = $2`,
		m.tenant.ID, m.maya.UserID); err != nil {
		t.Fatal(err)
	}
	m.triage() // notices, and re-places
	m.routeScripts(scriptFor{"SINCEMAIL", []anthropic.Response{
		callTool("create_task", map[string]any{"title": "Since the renumbering", "source_email_uid": uid}),
		finishOnly("read"),
	}})
	m.triage()
	if len(m.callsMentioning("SINCEMAIL")) == 0 {
		t.Fatal("mail that arrived before the renumbering was noticed was never triaged")
	}
	var key string
	if err := m.pool.QueryRow(m.ctx,
		`SELECT COALESCE(dedup_key, '') FROM app_tasks WHERE tenant_id = $1 AND title = 'Since the renumbering'`,
		m.tenant.ID).Scan(&key); err != nil {
		t.Fatalf("the task from the renumbered mailbox: %v", err)
	}
	if strings.Count(key, ":") != 3 || !strings.HasSuffix(key, fmt.Sprintf(":%d", uid)) {
		t.Errorf("dedup key after a renumbering = %q, want email:<user>:<uidvalidity>:<uid>", key)
	}
}
