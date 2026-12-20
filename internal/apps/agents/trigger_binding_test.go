package agents

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

func TestTriggerRegistry(t *testing.T) {
	f := registerFake(t, nil)
	if err := agenthooks.RegisterTriggerKind(agenthooks.TriggerKind{Name: f.name}); err == nil {
		t.Error("registering a name twice should fail")
	}
	if err := agenthooks.RegisterTriggerKind(agenthooks.TriggerKind{}); err == nil {
		t.Error("a kind needs a name")
	}
	if _, ok := agenthooks.TriggerKindByName(f.name); !ok {
		t.Error("the kind should be found by name")
	}
	var seen []string
	agenthooks.OnTriggerKind(func(k agenthooks.TriggerKind) { seen = append(seen, k.Name) })
	late := registerFake(t, nil)
	if !slices.Contains(seen, f.name) || !slices.Contains(seen, late.name) {
		t.Errorf("a listener should hear the kinds registered before and after it: %v", seen)
	}
	prev := ""
	for _, k := range agenthooks.TriggerKinds() {
		if k.Name < prev {
			t.Errorf("kinds should be sorted: %s after %s", k.Name, prev)
		}
		prev = k.Name
	}
}

func TestPoll_OpensDedupedTasksTaggedWithTheBinding(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	f := registerFake(t, nil)
	f.onPoll = opensOne("fake:")
	b := w.bind(f.name, a.Name)

	if err := w.poll(f.name); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if err := w.poll(f.name); err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if n := len(w.runs()); n != 1 {
		t.Fatalf("runs = %d, want one task and one run across two polls", n)
	}
	run := w.onlyRun()
	tk, _ := w.taskNow(*run.TaskID)
	if tk.TriggerBindingID == nil || *tk.TriggerBindingID != b.ID {
		t.Errorf("task binding = %v, want %s", tk.TriggerBindingID, b.ID)
	}
	if got := w.bindingNow(b.ID); got.Status != bindingOK || got.LastPolled == nil {
		t.Errorf("binding after polls: status %q polled %v", got.Status, got.LastPolled)
	}
	if people := f.lastPoll().People; people != nil {
		t.Errorf("a kind that is not personal gets no people, got %v", people)
	}
}

func TestPoll_RefusedBindingDoesNothingAndSaysWhy(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	f := registerFake(t, nil)
	b := w.bind(f.name, a.Name)

	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disabling: %v", err)
	}
	if err := w.poll(f.name); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if f.pollCount() != 0 {
		t.Error("a refused binding must not be polled")
	}
	if got := w.bindingNow(b.ID); got.Status != bindingRefused || !strings.Contains(got.LastError, "disabled") {
		t.Errorf("binding = %q / %q, want refused because the agent is disabled", got.Status, got.LastError)
	}

	// Back on, it is polled again, and a kind's failure is recorded.
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{Enabled: ptr(true)}); err != nil {
		t.Fatalf("enabling: %v", err)
	}
	f.onPoll = func(context.Context, agenthooks.PollInput) error { return context.DeadlineExceeded }
	if err := w.poll(f.name); err == nil {
		t.Error("the kind's failure should come back from the poll")
	}
	if got := w.bindingNow(b.ID); got.Status != bindingError || got.LastError == "" {
		t.Errorf("binding = %q / %q, want error", got.Status, got.LastError)
	}

	// A role the agent no longer has refuses it too.
	if _, err := w.svc.SetRoles(w.ctx, w.admin, a.Name, nil); err != nil {
		t.Fatalf("clearing roles: %v", err)
	}
	f.onPoll = nil
	n := f.pollCount()
	_ = w.poll(f.name)
	if f.pollCount() != n || !strings.Contains(w.bindingNow(b.ID).LastError, "role") {
		t.Errorf("an agent without the role should be refused: %q", w.bindingNow(b.ID).LastError)
	}
	// Disabled bindings are not examined.
	if _, err := w.svc.UpdateBinding(w.ctx, w.admin, b.ID, BindingInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("switching it off must be allowed even when it is refused: %v", err)
	}
}

func TestBindings_TenantIsolation(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	f := registerFake(t, nil)
	b := w.bind(f.name, a.Name)

	other, err := models.UpsertTenant(w.ctx, w.pool, "T_other_"+uuid.NewString(), "other", "x",
		models.SanitizeSlug("other-"+uuid.NewString(), "T"), nil, nil)
	if err != nil {
		t.Fatalf("second tenant: %v", err)
	}
	t.Cleanup(func() { dropTenant(t, w.pool, other.ID) })

	if err := w.svc.PollKind(w.ctx, f.name, other.ID); err != nil || f.pollCount() != 0 {
		t.Errorf("polling another tenant touched this one's binding: %v, %d polls", err, f.pollCount())
	}
	if got, _ := getBinding(w.ctx, w.pool, other.ID, b.ID); got != nil {
		t.Error("another tenant can load the binding")
	}
	stranger := &services.Caller{TenantID: other.ID, UserID: uuid.New(), IsAdmin: true}
	if err := w.svc.DeleteBinding(w.ctx, stranger, b.ID); err == nil {
		t.Error("an admin of another tenant deleted the binding")
	}
	if vs, err := w.svc.ListBindings(w.ctx, stranger, "", ""); err != nil || len(vs) != 0 {
		t.Errorf("another tenant lists %d bindings (%v)", len(vs), err)
	}
	if _, err := w.svc.SetOptin(w.ctx, stranger, b.ID, true); err == nil {
		t.Error("someone in another tenant opted in to the binding")
	}
}

func TestUntrustedGuard_AtBindTime(t *testing.T) {
	w := newWorld(t)
	risky := w.agent("Sender", externalTool(t))
	safe := w.agent("Reader", "add_task_comment")
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.UntrustedInput = true })

	if _, err := w.svc.CreateBinding(w.ctx, w.admin, BindingInput{Kind: f.name, Agent: ptr(risky.Name), Role: ptr(roleMarketing)}); err == nil ||
		!strings.Contains(err.Error(), "leaves Kit") {
		t.Errorf("binding an untrusted kind to an agent with an external tool: %v", err)
	}
	b := w.bind(f.name, safe.Name)
	// Pointing an existing binding at the risky agent is refused too.
	if _, err := w.svc.UpdateBinding(w.ctx, w.admin, b.ID, BindingInput{Agent: ptr(risky.Name)}); err == nil {
		t.Error("moving the binding to an agent with an external tool should be refused")
	}
	if w.bindingNow(b.ID).AgentUserID != safe.UserID {
		t.Error("the refused change was saved")
	}
}

func TestUntrustedGuard_WhenToolsChange(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Reader")
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.UntrustedInput = true })
	b := w.bind(f.name, a.Name)
	tool := externalTool(t)

	if _, err := w.svc.GrantTool(w.ctx, w.admin, a.Name, tool); err == nil || !strings.Contains(err.Error(), b.ID.String()) {
		t.Errorf("granting an external tool under an untrusted binding: %v", err)
	}
	if _, err := w.svc.GrantTool(w.ctx, w.admin, a.Name, "add_task_comment"); err != nil {
		t.Errorf("a tool that stays in Kit is fine: %v", err)
	}
	// With the binding off, the grant goes through, and turning the
	// binding back on is then what is refused.
	if _, err := w.svc.UpdateBinding(w.ctx, w.admin, b.ID, BindingInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disabling: %v", err)
	}
	if _, err := w.svc.GrantTool(w.ctx, w.admin, a.Name, tool); err != nil {
		t.Fatalf("grant with the binding off: %v", err)
	}
	if _, err := w.svc.UpdateBinding(w.ctx, w.admin, b.ID, BindingInput{Enabled: ptr(true)}); err == nil {
		t.Error("enabling the binding of an agent that holds an external tool should be refused")
	}
}

func TestUntrustedGuard_AtPollAndRunStart(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Reader")
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.UntrustedInput = true })
	f.onPoll = opensOne("untrusted:")
	b := w.bind(f.name, a.Name)

	if err := w.poll(f.name); err != nil || len(w.runs()) != 1 {
		t.Fatalf("first poll: %v, %d runs", err, len(w.runs()))
	}
	// A grant that got round the check (straight into the table) is
	// caught when the queued run starts: it fails without calling the model.
	if err := grantTool(w.ctx, w.pool, w.tenant.ID, a.UserID, externalTool(t), w.admin.UserID); err != nil {
		t.Fatalf("granting behind the service's back: %v", err)
	}
	w.runDue()
	run := w.onlyRun()
	if run.Status != StatusFailed || !strings.Contains(run.Error, "leaves Kit") {
		t.Errorf("run = %s / %q, want failed by the untrusted-input guard", run.Status, run.Error)
	}
	if n := len(w.llm.calls()); n != 0 {
		t.Errorf("the model was called %d time(s)", n)
	}
	// And a later poll is refused before it fetches anything.
	n := f.pollCount()
	_ = w.poll(f.name)
	if f.pollCount() != n || w.bindingNow(b.ID).Status != bindingRefused {
		t.Errorf("poll after the grant: polls %d->%d, status %s", n, f.pollCount(), w.bindingNow(b.ID).Status)
	}
}

func TestOpen_SubjectOnlyForKindsThatSetOne(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	plain := registerFake(t, nil)
	setter := registerFake(t, func(k *agenthooks.TriggerKind) { k.SetsSubject = true; k.Personal = true })
	w.bind(plain.name, a.Name)
	w.bind(setter.name, a.Name)
	person := w.maya.UserID
	w.primaryRole(w.maya, roleMarketing)

	var plainErr, strangerErr, okErr error
	var opened agenthooks.Opened
	plain.onPoll = func(ctx context.Context, in agenthooks.PollInput) error {
		_, plainErr = in.Open(ctx, agenthooks.TaskSpec{Title: "x", DedupKey: "k1" + uuid.NewString(), Subject: &person})
		return nil
	}
	setter.onPoll = func(ctx context.Context, in agenthooks.PollInput) error {
		_, strangerErr = in.Open(ctx, agenthooks.TaskSpec{Title: "x", DedupKey: "k2" + uuid.NewString(), Subject: &person})
		other := w.omar.UserID
		_, err := in.Open(ctx, agenthooks.TaskSpec{Title: "x", DedupKey: "k3" + uuid.NewString(), Subject: &other})
		if err == nil {
			t.Error("a subject who did not opt in was accepted")
		}
		return nil
	}
	_ = w.poll(plain.name)
	_ = w.poll(setter.name)
	if plainErr == nil {
		t.Error("a kind without sets_subject put a subject on a task")
	}
	if strangerErr == nil {
		t.Error("a personal kind opened a task about someone who has not opted in")
	}

	// Opt in, and it goes through, with the person as the task's subject.
	setterBinding, _ := listBindings(w.ctx, w.pool, w.tenant.ID, setter.name, nil, false)
	if _, err := w.svc.SetOptin(w.ctx, w.maya, setterBinding[0].ID, true); err != nil {
		t.Fatalf("opting in: %v", err)
	}
	setter.onPoll = func(ctx context.Context, in agenthooks.PollInput) error {
		opened, okErr = in.Open(ctx, agenthooks.TaskSpec{Title: "x", DedupKey: "k4" + uuid.NewString(), Subject: &person})
		return nil
	}
	_ = w.poll(setter.name)
	if okErr != nil || opened.TaskID == uuid.Nil {
		t.Fatalf("opted-in subject: %v %+v", okErr, opened)
	}
	if tk, _ := w.taskNow(opened.TaskID); tk.OnBehalfOf == nil || *tk.OnBehalfOf != person {
		t.Errorf("task subject = %v, want %s", tk.OnBehalfOf, person)
	}
}

func TestOptin_FiltersPeopleAndIsPersonal(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.Personal = true })
	b := w.bind(f.name, a.Name)

	_ = w.poll(f.name)
	if p := f.lastPoll().People; p == nil || len(p) != 0 {
		t.Errorf("with nobody opted in a personal kind sees an empty, non-nil list, got %#v", p)
	}
	for _, c := range []*services.Caller{w.maya, w.omar} {
		if _, err := w.svc.SetOptin(w.ctx, c, b.ID, true); err != nil {
			t.Fatalf("opting in: %v", err)
		}
	}
	if _, err := w.svc.SetOptin(w.ctx, w.omar, b.ID, false); err != nil {
		t.Fatalf("opting out: %v", err)
	}
	_ = w.poll(f.name)
	if p := f.lastPoll().People; len(p) != 1 || p[0] != w.maya.UserID {
		t.Errorf("people = %v, want only Maya", p)
	}

	// Not for an agent, and not for a binding that reads nobody's data.
	agentCaller := w.callerFor(a.UserID)
	if _, err := w.svc.SetOptin(w.ctx, agentCaller, b.ID, true); err == nil {
		t.Error("an agent opted a person in")
	}
	plain := registerFake(t, nil)
	pb := w.bind(plain.name, a.Name)
	if _, err := w.svc.SetOptin(w.ctx, w.maya, pb.ID, true); err == nil {
		t.Error("opt-in to a kind that is not personal should be refused")
	}
	// Maya's switch is Maya's: no tool argument names another person.
	if out := w.mustMCP(w.omar, toolSetOptin, map[string]any{"binding_id": b.ID.String(), "enabled": true}); !strings.Contains(out, "opted in") {
		t.Errorf("opt-in over MCP: %s", out)
	}
	_ = w.poll(f.name)
	if p := f.lastPoll().People; len(p) != 2 {
		t.Errorf("people = %v, want Maya and Omar", p)
	}
}

func TestBindings_WhoMayChangeThem(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper")
	f := registerFake(t, nil)
	in := BindingInput{Kind: f.name, Agent: ptr(a.Name), Role: ptr(roleMarketing)}

	if _, err := w.svc.CreateBinding(w.ctx, w.omar, in); err == nil {
		t.Error("someone outside the role made a binding")
	}
	b, err := w.svc.CreateBinding(w.ctx, w.maya, in)
	if err != nil {
		t.Fatalf("a member of the role should be able to: %v", err)
	}
	if _, err := w.svc.UpdateBinding(w.ctx, w.omar, b.ID, BindingInput{Enabled: ptr(false)}); err == nil {
		t.Error("someone outside the role changed the binding")
	}
	if err := w.svc.DeleteBinding(w.ctx, w.omar, b.ID); err == nil {
		t.Error("someone outside the role deleted the binding")
	}
	// A member can't hand a binding to a role they are not in.
	if _, err := w.svc.UpdateBinding(w.ctx, w.maya, b.ID, BindingInput{Role: ptr("kitchen")}); err == nil {
		t.Error("moved a binding into a role the caller is not in")
	}
	if vs, _ := w.svc.ListBindings(w.ctx, w.omar, "", ""); len(vs) != 0 {
		t.Errorf("Omar sees %d bindings of a role he is not in", len(vs))
	}
	if err := w.svc.DeleteBinding(w.ctx, w.admin, b.ID); err != nil {
		t.Errorf("an admin may delete it: %v", err)
	}
}
