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
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

const triageName = "Inbox Triage"

type mailWorld struct {
	*world
	api  *keyedAPI
	imap *emailtest.Server
	// sched is the triage schedule once on() has been called.
	sched *Schedule
}

// newMailWorld wires the mailbox credentials the way cmd/kit does, makes
// the built-in triage agent (off: it has no schedule yet), and refuses
// any network call that is not to this process.
func newMailWorld(t *testing.T) *mailWorld {
	t.Helper()
	m := newMailWorldBare(t)
	out := m.mustMCP(m.admin, toolAddBuiltin, map[string]any{"kind": task.BuiltinInboxTriage})
	if !strings.Contains(out, "schedule_agent") || !strings.Contains(out, task.SubjectSetEmailIntake) {
		t.Fatalf("add_builtin_agent should say how to turn triage on: %s", out)
	}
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
	t.Cleanup(func() {
		email.Configure(nil)
		task.Configure(nil, nil, nil, nil, nil)
	})
	// The legacy scan opens the workspace's Slack token before it runs.
	token, err := enc.Encrypt("xoxb-fake-not-a-token")
	if err != nil {
		t.Fatalf("encrypting bot token: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE tenants SET bot_token = $2 WHERE id = $1`, w.tenant.ID, token); err != nil {
		t.Fatalf("setting bot token: %v", err)
	}
	return m
}

// mailbox connects a person's mailbox and turns their email intake on.
func (m *mailWorld) mailbox(c *services.Caller, address string) *emailtest.Mailbox {
	m.t.Helper()
	mb := m.imap.Connect(m.ctx, m.pool, instance.enc, m.tenant.ID, c.UserID, address)
	if _, err := models.UpsertEmailIntake(m.ctx, m.pool, m.tenant.ID, c.UserID, true, "* * * * *", ""); err != nil {
		m.t.Fatalf("turning intake on: %v", err)
	}
	return mb
}

// on turns inbox triage on, the way the built-in's own instructions say.
func (m *mailWorld) on() {
	m.t.Helper()
	out := m.mustMCP(m.admin, toolScheduleAgent, map[string]any{
		"agent": triageName, "subjects": task.SubjectSetEmailIntake,
		"cron_expr": "1,16,31,46 * * * *", "instructions": "Triage the new mail.",
	})
	list, err := m.svc.ListSchedules(m.ctx, m.admin, "")
	if err != nil || len(list) != 1 {
		m.t.Fatalf("after %q: schedules = %v, %v", out, list, err)
	}
	m.sched = &list[0]
}

func (m *mailWorld) pause(paused bool) {
	m.t.Helper()
	if _, err := m.svc.UpdateSchedule(m.ctx, m.admin, m.sched.ID, ScheduleUpdate{Paused: &paused}); err != nil {
		m.t.Fatalf("pausing=%v: %v", paused, err)
	}
}

// intakeDue makes everyone's own intake schedule due again: it is per
// minute here, and a test fires several times within one.
func (m *mailWorld) intakeDue() {
	m.t.Helper()
	if _, err := m.pool.Exec(m.ctx,
		`UPDATE app_task_email_intake SET last_run_at = timestamptz '2020-01-01 00:00+00' WHERE tenant_id = $1 AND last_run_at IS NOT NULL`,
		m.tenant.ID); err != nil {
		m.t.Fatalf("making intake due: %v", err)
	}
}

// triage fires the triage schedule and runs what it queued.
func (m *mailWorld) triage() {
	m.t.Helper()
	m.intakeDue()
	m.fire(m.sched)
}

// legacySweep runs the legacy intake's scheduled pass for the tenant.
func (m *mailWorld) legacySweep() {
	m.t.Helper()
	m.intakeDue()
	if err := task.SweepEmailIntake(llmkeys.Stamp(m.ctx, m.pool, instance.enc, m.tenant.ID), m.tenant.ID); err != nil {
		m.t.Fatalf("legacy sweep: %v", err)
	}
}

func (m *mailWorld) intake(c *services.Caller) *models.EmailIntake {
	m.t.Helper()
	in, err := models.GetEmailIntake(m.ctx, m.pool, m.tenant.ID, c.UserID)
	if err != nil || in == nil {
		m.t.Fatalf("loading intake: %v", err)
	}
	return in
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
