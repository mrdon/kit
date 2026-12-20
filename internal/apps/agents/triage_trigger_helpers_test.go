package agents

// A world for the email.new_mail trigger: a mailbox host, an agent with
// triage's tools and no schedule, and ways to bind it, opt people in, poll
// and run what the poll queued.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/services"
)

const mailAgentName = "Mail Triage"

var mailTools = []string{
	"search_emails", "read_email", "find_similar_tasks", "create_task", "create_briefing",
	"save_memory", "search_memories", "forget_memory",
}

// newTriggerMail is a mail world with a triage agent and no schedule or
// binding. A run is woken again the moment a poll asks, not half an hour on.
func newTriggerMail(t *testing.T) *mailWorld {
	t.Helper()
	m := newMailWorldBare(t)
	old := rewakeAfter
	rewakeAfter = 0
	t.Cleanup(func() { rewakeAfter = old })
	m.agent(mailAgentName, mailTools...)
	return m
}

// connect gives a person a mailbox with no built-in intake behind it.
func (m *mailWorld) connect(c *services.Caller, address string) *emailtest.Mailbox {
	m.t.Helper()
	return m.imap.Connect(m.ctx, m.pool, instance.enc, m.tenant.ID, c.UserID, address)
}

// bindMail connects the email.new_mail kind to an agent.
func (m *mailWorld) bindMail(agent string) *TriggerBinding {
	m.t.Helper()
	return m.bind(task.TriggerEmailNewMail, agent)
}

func (m *mailWorld) optIn(c *services.Caller, b *TriggerBinding, on bool) {
	m.t.Helper()
	if _, err := m.svc.SetOptin(m.ctx, c, b.ID, on); err != nil {
		m.t.Fatalf("opting in=%v: %v", on, err)
	}
}

// pollMail polls the kind and runs what it queued.
func (m *mailWorld) pollMail() {
	m.t.Helper()
	if err := m.poll(task.TriggerEmailNewMail); err != nil {
		m.t.Fatalf("polling email.new_mail: %v", err)
	}
	m.drain()
}

// drain runs queued runs until none is left.
func (m *mailWorld) drain() {
	m.t.Helper()
	for range 8 {
		m.runDue()
		queued := false
		for _, r := range m.runs() {
			queued = queued || r.Status == StatusQueued
		}
		if !queued {
			return
		}
	}
}

// boxState is where one binding has read one person's mailbox to.
type boxState struct {
	Found    bool
	LastUID  int64
	Pending  *uuid.UUID
	Shown    bool
	Failures int
	Size     *int
	Fetch    int
}

func (m *mailWorld) boxState(b *TriggerBinding, c *services.Caller) boxState {
	m.t.Helper()
	var s boxState
	err := m.pool.QueryRow(m.ctx, `
		SELECT true, last_uid, pending_batch_id, pending_shown, failures, batch_size, fetch_failures
		FROM app_task_triage_mailboxes WHERE tenant_id = $1 AND binding_id = $2 AND user_id = $3`,
		m.tenant.ID, b.ID, c.UserID).Scan(&s.Found, &s.LastUID, &s.Pending, &s.Shown, &s.Failures, &s.Size, &s.Fetch)
	if err != nil && !strings.Contains(err.Error(), "no rows") {
		m.t.Fatalf("reading a mailbox's place: %v", err)
	}
	return s
}

// mailTasks lists the batch tasks a binding opened, oldest first.
func (m *mailWorld) mailTasks(b *TriggerBinding) []taskRow {
	m.t.Helper()
	var out []taskRow
	for _, tk := range m.tasks() {
		var n int
		if err := m.pool.QueryRow(m.ctx, `SELECT count(*) FROM app_tasks WHERE tenant_id = $1 AND id = $2 AND trigger_binding_id = $3`,
			m.tenant.ID, tk.ID, b.ID).Scan(&n); err != nil {
			m.t.Fatalf("checking a task's binding: %v", err)
		}
		if n == 1 {
			out = append(out, tk)
		}
	}
	return out
}

// deliverN puts n messages whose subjects are BATCH-01-END .. BATCH-nn-END
// in a mailbox.
func deliverN(box *emailtest.Mailbox, n int) {
	for i := 1; i <= n; i++ {
		box.Deliver(emailtest.Mail{From: "Dana Sender <dana@acme.test>", Subject: fmt.Sprintf("BATCH-%02d-END", i), Text: "please confirm"})
	}
}

// behaveAs makes the scripted model act one way for every run.
func (m *mailWorld) behaveAs() *behave { return m.behave() }

// firstRequestAfter is the first model request made after n calls.
func (m *mailWorld) firstRequestAfter(n int) anthropic.Request { return m.firstCallAfter(n) }
