package task

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// TestPersonalTask: a task a personal trigger opens is scoped to its
// person. The person, its assignee agent and admins read and write it; a
// role-mate of the person, on every path, does not.
func TestPersonalTask(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	saved := OnAgentWork
	OnAgentWork = AgentWorkHooks{
		CheckCode: func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (string, error) { return "", nil },
		CodeWake:  func(context.Context, *Task) error { return nil },
	}
	t.Cleanup(func() { OnAgentWork = saved })

	mate, err := models.GetOrCreateUser(ctx, f.pool, f.tenant.ID, "U_mate", "Carol", "")
	if err != nil {
		t.Fatalf("creating a role-mate: %v", err)
	}
	if err := models.AssignRole(ctx, f.pool, f.tenant.ID, mate.ID, models.RoleMember); err != nil {
		t.Fatalf("assigning role: %v", err)
	}
	agent, err := models.GetOrCreateUser(ctx, f.pool, f.tenant.ID, "U_agent", "Agent", "")
	if err != nil {
		t.Fatalf("creating the agent: %v", err) // holds no role at all
	}
	res, err := f.svc.OpenForAgent(ctx, AgentTask{
		TenantID: f.tenant.ID, App: "email", AgentUserID: agent.ID, Title: "Reply to the landlord",
		DedupKey: "personal:1", Subject: &f.alice.ID, Personal: true,
	})
	if err != nil || res.Task == nil {
		t.Fatalf("opening a personal task for a roleless agent: %+v %v", res, err)
	}
	id := res.Task.ID

	subject, admin, mateC := f.caller(t, f.alice), f.caller(t, f.admin), f.caller(t, mate)
	agentC := f.caller(t, agent)
	for who, c := range map[string]*services.Caller{"subject": subject, "agent": agentC, "admin": admin} {
		checkPersonal(t, f, who, c, id, true)
	}
	for who, c := range map[string]*services.Caller{"role-mate": mateC, "another member": f.caller(t, f.bob)} {
		checkPersonal(t, f, who, c, id, false)
	}
}

func checkPersonal(t *testing.T, f *fixture, who string, c *services.Caller, id uuid.UUID, want bool) {
	t.Helper()
	ctx := context.Background()
	listed, err := f.svc.List(ctx, c, TaskFilters{})
	if err != nil {
		t.Fatalf("%s list: %v", who, err)
	}
	if got := hasTask(listed, id); got != want {
		t.Errorf("%s: list shows it = %v, want %v", who, got, want)
	}
	if _, _, err := f.svc.Get(ctx, c, id); (err == nil) != want {
		t.Errorf("%s: get = %v, want allowed %v", who, err, want)
	}
	if err := f.svc.AddComment(ctx, c, id, "hello"); (err == nil) != want {
		t.Errorf("%s: comment = %v, want allowed %v", who, err, want)
	}
	title := "renamed by " + who
	if _, err := f.svc.Update(ctx, c, id, UpdateInput{Title: &title}); (err == nil) != want {
		t.Errorf("%s: update = %v, want allowed %v", who, err, want)
	}
	if _, err := f.svc.History(ctx, c, id, 10); (err == nil) != want {
		t.Errorf("%s: history = %v, want allowed %v", who, err, want)
	}
	if who == "admin" {
		return // the feed is personal even for admins
	}
	feed, err := listStackTasks(ctx, f.pool, c, 50, stackAllOpen)
	if err != nil {
		t.Fatalf("%s feed: %v", who, err)
	}
	// The agent's work is not a card for the person (it is for the agent).
	want = want && who != "subject"
	if got := containsStackTask(feed, id); got != want {
		t.Errorf("%s: feed shows it = %v, want %v", who, got, want)
	}
}

func hasTask(ts []Task, id uuid.UUID) bool {
	for i := range ts {
		if ts[i].ID == id {
			return true
		}
	}
	return false
}

func TestPersonalTask_StaysPersonal(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	saved := OnAgentWork
	OnAgentWork = AgentWorkHooks{
		CheckCode: func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (string, error) { return "", nil },
		CodeWake:  func(context.Context, *Task) error { return nil },
	}
	t.Cleanup(func() { OnAgentWork = saved })
	res, err := f.svc.OpenForAgent(ctx, AgentTask{
		TenantID: f.tenant.ID, App: "email", AgentUserID: f.bob.ID, Title: "Mine",
		DedupKey: "personal:2", Subject: &f.alice.ID, Personal: true,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	alice := f.caller(t, f.alice)
	role := "founders"
	if _, err := f.svc.Update(ctx, f.caller(t, f.admin), res.Task.ID, UpdateInput{NewRoleName: &role}); err == nil {
		t.Error("a personal task was moved into a role")
	}
	carol := f.admin.ID
	if _, err := f.svc.Update(ctx, alice, res.Task.ID, UpdateInput{NewAssigneeUserID: &carol}); err == nil ||
		!strings.Contains(err.Error(), "personal task") {
		t.Errorf("handing a personal task to another person: %v", err)
	}
	if _, err := f.svc.OpenForAgent(ctx, AgentTask{
		TenantID: f.tenant.ID, AgentUserID: f.bob.ID, Title: "x", DedupKey: "personal:3", Personal: true,
	}); err == nil {
		t.Error("a personal task needs a subject")
	}

	// No tool input can ask for one: the inputs the tools decode into have
	// nowhere to put a user scope or a personal flag.
	for _, typ := range []reflect.Type{reflect.TypeFor[CreateInput](), reflect.TypeFor[UpdateInput]()} {
		for i := range typ.NumField() {
			n := strings.ToLower(typ.Field(i).Name)
			if strings.Contains(n, "personal") || strings.Contains(n, "userscope") || n == "scopeid" {
				t.Errorf("%s has field %s: a tool could create a personal task", typ.Name(), typ.Field(i).Name)
			}
		}
	}
	// Creating through the ordinary path always lands in a role.
	made, err := f.svc.Create(ctx, alice, CreateInput{Title: "ordinary"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	row, err := getScopeRow(ctx, f.pool, f.tenant.ID, made.ScopeID)
	if err != nil || row.RoleID == nil || row.UserID != nil {
		t.Errorf("an ordinary task's scope = %+v (%v), want a role scope", row, err)
	}
}

// A personal task an agent is working (a batch of mail) is the agent's
// work: it is not a card in the person's swipe feed, though list and get
// still show it to them.
func TestPersonalTask_AssignedToAnAgentIsNotInThePersonsFeed(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	saved := OnAgentWork
	OnAgentWork = AgentWorkHooks{
		CheckCode: func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (string, error) { return "", nil },
		CodeWake:  func(context.Context, *Task) error { return nil },
	}
	t.Cleanup(func() { OnAgentWork = saved })
	res, err := f.svc.OpenForAgent(ctx, AgentTask{
		TenantID: f.tenant.ID, App: "email", AgentUserID: f.bob.ID, Title: "Mail for Alice",
		DedupKey: "personal:feed", Subject: &f.alice.ID, Personal: true,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	alice := f.caller(t, f.alice)
	for _, set := range []stackTaskSet{stackActive, stackAllOpen} {
		got, err := listStackTasks(ctx, f.pool, alice, 50, set)
		if err != nil {
			t.Fatalf("feed: %v", err)
		}
		for _, st := range got {
			if st.ID == res.Task.ID {
				t.Errorf("an agent's personal task is in the person's feed (set %v)", set)
			}
		}
	}
	if _, _, err := f.svc.Get(ctx, alice, res.Task.ID); err != nil {
		t.Errorf("the person can no longer open their own task: %v", err)
	}
}
