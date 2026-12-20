package agents

// Teaching inbox triage from a cancelled task, and its task tools.

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

func TestTriage_CancellingWithAReasonTeachesTheAgentAboutThatPersonOnly(t *testing.T) {
	m := newMailWorld(t)
	pat := m.person("Pat Kitchen", "kitchen")
	m.primaryRole(m.maya, roleMarketing)
	m.primaryRole(pat, "kitchen")
	mayaBox, patBox := m.mailbox(m.maya, "maya@gravity.test"), m.mailbox(pat, "pat@gravity.test")
	m.on()
	m.triage()

	uid := mayaBox.Deliver(emailtest.Mail{From: "Deals <deals@shop.test>", Subject: "DEALSMAIL weekly offers", Text: "Ten percent off."})
	m.routeScripts(
		scriptFor{"DEALSMAIL", []anthropic.Response{
			callTool("find_similar_tasks", map[string]any{"query": "weekly offers deals"}),
			callTool("create_task", map[string]any{"title": "Look at weekly offers", "source_email_uid": uid}),
			finishOnly("1 read, 1 task"),
		}},
		scriptFor{"PATSMAIL", []anthropic.Response{finishOnly("1 read")}},
		scriptFor{"DEALSAGAIN", []anthropic.Response{finishOnly("1 read, ignored per standing instruction")}},
	)
	m.triage()
	tasks := m.madeTasks()
	if len(tasks) != 1 {
		t.Fatalf("tasks = %+v", tasks)
	}
	id := tasks[0].ID.String()
	if calls := m.callsMentioning("DEALSMAIL"); len(calls) != 3 || !strings.Contains(requestText(t, calls[1]), "No similar tasks") {
		t.Fatalf("find_similar_tasks in the run: %d calls", len(calls))
	}

	rules := func(c *services.Caller) []models.Memory {
		t.Helper()
		got, err := services.NewMemoryService(m.pool).Search(m.ctx, c, services.MemoryQuery{Scope: models.MemoryClassAgentUser, Agent: triageName})
		if err != nil {
			t.Fatalf("listing rules: %v", err)
		}
		return got
	}
	// Someone else cancelling it teaches nothing, even when they ask to.
	out := m.mustMCPApp("task", m.admin, "cancel_task", map[string]any{"task_id": id, "reason": "noise", "ignore_similar": true})
	if !strings.Contains(out, "Nothing was saved") || len(rules(m.maya)) != 0 || len(rules(m.admin)) != 0 {
		t.Fatalf("an admin cancelling Maya's triaged task: %s", out)
	}
	if _, isErr := m.appMCP("task", m.omar, "cancel_task", map[string]any{"task_id": id, "reason": "x", "ignore_similar": true}); !isErr {
		t.Fatal("someone outside the role cancelled the task")
	}
	// Maya, with a reason: the reason is recorded and she is asked.
	out = m.mustMCPApp("task", m.maya, "cancel_task", map[string]any{"task_id": id, "reason": "I never read these"})
	if !strings.Contains(out, "ignore similar mail") || !strings.Contains(out, "deals@shop.test") || len(rules(m.maya)) != 0 {
		t.Fatalf("cancelling with a reason should offer, not save: %s", out)
	}
	// Yes, on the other surface.
	out, err := m.loopTool(m.maya, "cancel_task", map[string]any{"task_id": id, "reason": "I never read these", "ignore_similar": true})
	if err != nil || !strings.Contains(out, "Saved for "+triageName) {
		t.Fatalf("saying yes: %q, %v", out, err)
	}
	saved := rules(m.maya)
	if len(saved) != 1 {
		t.Fatalf("Maya's rules for the agent = %d, want 1", len(saved))
	}
	r := saved[0]
	if r.Kind != models.MemoryKindFeedback || r.SubjectUserID == nil || *r.SubjectUserID != m.maya.UserID ||
		r.AuthorUserID == nil || *r.AuthorUserID != m.maya.UserID ||
		!strings.Contains(r.Content, "deals@shop.test") || !strings.Contains(r.Content, "I never read these") {
		t.Fatalf("the saved rule: %+v", r)
	}
	if len(rules(pat)) != 0 || len(rules(m.admin)) != 0 {
		t.Fatal("the rule is readable by someone it is not about")
	}

	// The next similar mail: the rule is in Maya's run and nobody else's,
	// and the run leaves the mail alone.
	mayaBox.Deliver(emailtest.Mail{From: "Deals <deals@shop.test>", Subject: "DEALSAGAIN weekly offers", Text: "Fifteen percent off."})
	patBox.Deliver(emailtest.Mail{From: "Deals <deals@shop.test>", Subject: "PATSMAIL weekly offers", Text: "Fifteen percent off."})
	m.triage()
	again := m.callsMentioning("DEALSAGAIN")
	if len(again) != 1 {
		t.Fatalf("Maya's next run made %d model calls", len(again))
	}
	text := requestText(t, again[0])
	if !strings.Contains(text, "Standing Instructions") || !strings.Contains(text, "Do not create tasks for mail from deals@shop.test") {
		t.Fatal("Maya's rule is not in her next run as a standing instruction")
	}
	pats := m.callsMentioning("PATSMAIL")
	if len(pats) != 1 || strings.Contains(requestText(t, pats[0]), "Do not create tasks for mail from deals@shop.test") {
		t.Fatal("Maya's rule reached a run about Pat")
	}
	if n := len(m.madeTasks()); n != 1 {
		t.Fatalf("the ignored mail made a task: %d tasks", n)
	}
}

func TestTriage_TaskToolsOnBothSurfaces(t *testing.T) {
	m := newMailWorld(t)
	m.primaryRole(m.maya, roleMarketing)
	made := m.mustMCPApp("task", m.maya, "create_task", map[string]any{"title": "Renew the liquor licence", "source_email_uid": 77})
	if !strings.Contains(made, "Renew the liquor licence") {
		t.Fatalf("create_task: %s", made)
	}
	// The same email again, on either surface, is the same task.
	again, _ := m.appMCP("task", m.maya, "create_task", map[string]any{"title": "Licence renewal", "source_email_uid": 77})
	loop, _ := m.loopTool(m.maya, "create_task", map[string]any{"title": "Licence renewal", "source_email_uid": 77})
	if !strings.Contains(strings.ToLower(again), "already") || !strings.Contains(strings.ToLower(loop), "already") || len(m.madeTasks()) != 1 {
		t.Fatalf("a second task for the same email: mcp %q, chat %q, %d tasks", again, loop, len(m.madeTasks()))
	}
	for name, find := range map[string]func(*services.Caller) string{
		"mcp": func(c *services.Caller) string {
			out, _ := m.appMCP("task", c, "find_similar_tasks", map[string]any{"query": "liquor licence renewal due"})
			return out
		},
		"chat": func(c *services.Caller) string {
			out, _ := m.loopTool(c, "find_similar_tasks", map[string]any{"query": "liquor licence renewal due"})
			return out
		},
	} {
		if out := find(m.maya); !strings.Contains(out, "Renew the liquor licence") {
			t.Errorf("%s: find_similar_tasks as Maya: %s", name, out)
		}
		if out := find(m.omar); strings.Contains(out, "Renew the liquor licence") {
			t.Errorf("%s: find_similar_tasks showed Omar a task outside his roles: %s", name, out)
		}
	}
	// A task that did not come from triaged mail cancels with its reason
	// and offers nothing.
	id := m.madeTasks()[0].ID
	out := m.mustMCPApp("task", m.maya, "cancel_task", map[string]any{"task_id": id.String(), "reason": "Done by phone", "ignore_similar": true})
	if !strings.Contains(out, "Cancelled task") || !strings.Contains(out, "did not come from an email") {
		t.Fatalf("cancel_task: %s", out)
	}
	if !m.taskHasComment(id, "Cancelled: Done by phone") {
		t.Error("the reason was not recorded on the task")
	}
}

func TestTriage_SomeoneWithNoTeamChosenGetsNoTaskAndIsTold(t *testing.T) {
	m := newMailWorld(t)
	// Maya is in marketing and, like everyone, in member: two roles and
	// no primary, which is where the legacy intake also stops.
	box := m.mailbox(m.maya, "maya@gravity.test")
	m.on()
	m.triage()
	uid := box.Deliver(emailtest.Mail{From: "a@x.test", Subject: "NOROLEMAIL", Text: "hello"})
	m.routeScripts(scriptFor{"NOROLEMAIL", []anthropic.Response{
		callTool("create_task", map[string]any{"title": "Answer", "source_email_uid": uid, "role_scope": roleMarketing}),
		finishOnly("could not"),
	}})
	m.triage()
	calls := m.callsMentioning("NOROLEMAIL")
	if len(calls) != 2 || !strings.Contains(requestText(t, calls[1]), "primary role") || len(m.madeTasks()) != 0 {
		t.Fatalf("a task was made for someone with no team chosen, or the run was not told why: %d tasks", len(m.madeTasks()))
	}
}

func (m *mailWorld) mustMCPApp(app string, c *services.Caller, name string, args map[string]any) string {
	m.t.Helper()
	out, isErr := m.appMCP(app, c, name, args)
	if isErr {
		m.t.Fatalf("%s as %s: %s", name, c.UserID, out)
	}
	return out
}

func (m *mailWorld) taskHasComment(id uuid.UUID, text string) bool {
	m.t.Helper()
	var n int
	if err := m.pool.QueryRow(m.ctx,
		`SELECT count(*) FROM app_task_events WHERE tenant_id = $1 AND task_id = $2 AND content = $3`,
		m.tenant.ID, id, text).Scan(&n); err != nil {
		m.t.Fatalf("reading task events: %v", err)
	}
	return n > 0
}
