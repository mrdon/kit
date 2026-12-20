package agents

// A world with mailboxes: the fake IMAP host, people with intake on, the
// built-in Inbox Triage agent and its schedule.

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	// The triage agent is granted read_attachment, which exists only in
	// a binary that links the attachment app, as cmd/kit does.
	_ "github.com/mrdon/kit/internal/apps/attachment"
	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

const triageName = "Inbox Triage"

type mailWorld struct {
	*world
	api  *keyedAPI
	imap *emailtest.Server
	// binding is the email.new_mail binding of the built-in Inbox Triage
	// agent that every person opts in to (mailbox).
	binding *TriggerBinding
}

// newMailWorld wires the mailbox credentials the way cmd/kit does, makes
// the built-in triage agent and binds email.new_mail to it, and refuses
// any network call that is not to this process.
func newMailWorld(t *testing.T) *mailWorld {
	t.Helper()
	m := newMailWorldBare(t)
	out := m.mustMCP(m.admin, toolAddBuiltin, map[string]any{"kind": task.BuiltinInboxTriage})
	if !strings.Contains(out, "create_trigger_binding") || !strings.Contains(out, task.TriggerEmailNewMail) {
		t.Fatalf("add_builtin_agent should say how to turn triage on: %s", out)
	}
	if _, err := m.svc.SetRoles(m.ctx, m.admin, triageName, []string{roleMarketing}); err != nil {
		t.Fatalf("giving triage its role: %v", err)
	}
	m.binding = m.bindMail(triageName)
	return m
}

// newMailWorldBare is the world without any agent: the mailbox host, the
// credentials and the refusal of outside network calls.
func newMailWorldBare(t *testing.T) *mailWorld {
	t.Helper()
	w := newWorld(t)
	noStartDelay(t)
	llmkeystest.RefuseOutsideCalls(t)
	m := &mailWorld{world: w, api: w.withKeys(), imap: emailtest.NewServer(t)}
	enc := instance.enc
	email.Configure(enc)
	task.Configure(nil, nil, enc, nil, instance.agent)
	old := rewakeAfter
	rewakeAfter = 0 // a run is woken again the moment a poll asks, not half an hour on
	t.Cleanup(func() {
		rewakeAfter = old
		email.Configure(nil)
		task.Configure(nil, nil, nil, nil, nil)
	})
	return m
}

// mailbox connects a person's mailbox and opts them in to the binding.
func (m *mailWorld) mailbox(c *services.Caller, address string) *emailtest.Mailbox {
	m.t.Helper()
	mb := m.imap.Connect(m.ctx, m.pool, instance.enc, m.tenant.ID, c.UserID, address)
	if m.binding != nil {
		m.optIn(c, m.binding, true)
	}
	return mb
}

// on is a stand-in from when triage had to be turned on: the binding
// exists from the start.
func (m *mailWorld) on() {}

// triage polls the binding and runs what it queued.
func (m *mailWorld) triage() {
	m.t.Helper()
	m.pollMail()
}

// runsAbout returns the tenant's runs about one person, oldest first.
func (m *mailWorld) runsAbout(c *services.Caller) []Run {
	m.t.Helper()
	var out []Run
	for _, r := range m.runs() {
		if r.OnBehalfOf != nil && *r.OnBehalfOf == c.UserID {
			out = append(out, r)
		}
	}
	return out
}

// taskRow is what a test needs to know about where a task landed.
type taskRow struct {
	ID       uuid.UUID
	Title    string
	Status   string
	Role     string
	Assignee *uuid.UUID
	Subject  *uuid.UUID
}

func (m *mailWorld) tasks() []taskRow {
	m.t.Helper()
	rows, err := m.pool.Query(m.ctx, `
		SELECT t.id, t.title, t.status, COALESCE(r.name, ''), t.assignee_user_id, t.on_behalf_of
		FROM app_tasks t
		JOIN scopes sc ON sc.id = t.scope_id AND sc.tenant_id = t.tenant_id
		LEFT JOIN roles r ON r.id = sc.role_id AND r.tenant_id = t.tenant_id
		WHERE t.tenant_id = $1 ORDER BY t.created_at, t.id`, m.tenant.ID)
	if err != nil {
		m.t.Fatalf("listing tasks: %v", err)
	}
	defer rows.Close()
	var out []taskRow
	for rows.Next() {
		var r taskRow
		if err := rows.Scan(&r.ID, &r.Title, &r.Status, &r.Role, &r.Assignee, &r.Subject); err != nil {
			m.t.Fatalf("scanning task: %v", err)
		}
		out = append(out, r)
	}
	return out
}

// madeTasks are the tasks agents made from mail: the batch tasks Kit opens
// for each batch (about the person, "Triage new mail for ...") are left out.
func (m *mailWorld) madeTasks() []taskRow {
	m.t.Helper()
	var out []taskRow
	for _, tk := range m.tasks() {
		if !strings.HasPrefix(tk.Title, "Triage new mail") {
			out = append(out, tk)
		}
	}
	return out
}

// callsMentioning returns the model requests whose text has needle.
func (m *mailWorld) callsMentioning(needle string) []anthropic.Request {
	m.t.Helper()
	var out []anthropic.Request
	for _, req := range m.llm.calls() {
		if strings.Contains(requestText(m.t, req), needle) {
			out = append(out, req)
		}
	}
	return out
}

// finishOnly is a run that does nothing but finish.
func finishOnly(summary string) anthropic.Response {
	return callTool(toolFinishTaskRun, map[string]any{"summary": summary, "outcome": OutcomeDone})
}

// ago is a moment in the past, for mail dates: fixtures never carry a
// date literal.
func ago(d time.Duration) time.Time { return time.Now().Add(-d).Truncate(time.Second) }

// primaryRole sets the team a person's own work goes to.
func (m *mailWorld) primaryRole(c *services.Caller, role string) {
	m.t.Helper()
	id, err := services.ResolveRoleID(m.ctx, m.pool, m.tenant.ID, role)
	if err != nil {
		m.t.Fatalf("loading role %s: %v", role, err)
	}
	if err := models.SetUserPrimaryRoleID(m.ctx, m.pool, m.tenant.ID, c.UserID, &id); err != nil {
		m.t.Fatalf("setting primary role: %v", err)
	}
}
