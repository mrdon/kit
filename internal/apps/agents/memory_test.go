package agents

// Scoped memory in a real run (docs/agent-swarm.md section 6): the index in
// the prompt, bodies through get_memory, and the run's subject deciding
// which "agent + user" memory exists for it. The scope matrix itself is
// tested where it lives, in internal/services/memory_*_test.go.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// agentAbout is an agent's caller in a run whose subject is that person.
func (w *world) agentAbout(agentID uuid.UUID, subject *services.Caller) *services.Caller {
	c := w.callerFor(agentID)
	if subject != nil {
		c.SubjectUserID = &subject.UserID
	}
	return c
}

// remember saves a memory through the service as c and returns its id.
func (w *world) remember(c *services.Caller, in services.MemorySave) uuid.UUID {
	w.t.Helper()
	res, err := services.New(w.pool, nil, "", nil).Memories.SaveMemory(w.ctx, c, in)
	if err != nil {
		w.t.Fatalf("saving memory %q: %v", in.Name, err)
	}
	return res.ID
}

// assignAbout creates a marketing task for an agent with a subject user.
func (w *world) assignAbout(title string, agentID uuid.UUID, subject *services.Caller) *task.Task {
	w.t.Helper()
	if subject == nil {
		return w.assign(title, agentID)
	}
	// A subject is only ever set by code: the trigger an app's sync uses.
	res, err := task.Service().OpenForAgent(w.ctx, task.AgentTask{
		TenantID: w.tenant.ID, App: "test", AgentUserID: agentID, RoleName: roleMarketing,
		Title: title, DedupKey: "test:" + uuid.NewString(), Subject: &subject.UserID,
	})
	if err != nil || res.Task == nil || res.Skipped != "" {
		w.t.Fatalf("opening task: %v (skipped %q)", err, res.Skipped)
	}
	return res.Task
}

func TestMemoryRun_IndexInPromptBodyByGetMemoryScopedBySubject(t *testing.T) {
	w := newWorld(t)
	// get_memory is not granted: every run has it, since every run has
	// the index. forget_memory is grantable now that it is scoped.
	a := w.agent("Inbox Triage", "save_memory", "search_memories", "forget_memory")
	other := w.agent("Promo Writer", "save_memory")

	w.remember(w.agentAbout(a.UserID, nil), services.MemorySave{Scope: "agent", Name: "triage-rules", Kind: "feedback",
		Description: "How to sort mail", Content: "BODY-RULES newsletters are never tasks"})
	w.remember(w.agentAbout(a.UserID, w.maya), services.MemorySave{Scope: "agent_user", Name: "maya-autopay",
		Description: "Maya's bills on autopay", Content: "BODY-MAYA the guild invoice is on autopay"})
	omars := w.remember(w.agentAbout(a.UserID, w.omar), services.MemorySave{Scope: "agent_user", Name: "omar-autopay",
		Description: "Omar's bills on autopay", Content: "BODY-OMAR the hop invoice is on autopay"})
	w.remember(w.agentAbout(other.UserID, nil), services.MemorySave{Scope: "agent", Name: "promo-voice",
		Description: "Promo Writer's voice", Content: "BODY-PROMO playful"})
	w.remember(w.maya, services.MemorySave{Scope: roleMarketing, Name: "no-prices", Kind: "feedback",
		Description: "No prices in posts", Content: "BODY-ROLE never post prices"})
	for i := range 6 {
		w.remember(w.maya, services.MemorySave{Scope: "tenant", Content: "TENANTNOTE " + strings.Repeat("x", i+1)})
	}

	// Run 1: a task about Maya.
	w.assignAbout("Sort Maya's mail", a.UserID, w.maya)
	w.llm.script(
		callTool("get_memory", map[string]any{"name": "maya-autopay"}),
		callTool("save_memory", map[string]any{"content": "BODY-NEW Maya files receipts under Finance", "scope": "agent_user",
			"name": "maya-receipts", "description": "Where Maya's receipts go", "kind": "fact"}),
		callTool("get_memory", map[string]any{"memory_id": omars.String()}),
		callTool("get_memory", map[string]any{"name": "omar-autopay"}),
		callTool("search_memories", map[string]any{"query": "autopay"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "sorted", "outcome": OutcomeDone}),
	)
	w.runDue()
	calls := w.llm.calls()
	if len(calls) != 6 {
		t.Fatalf("model calls = %d, want 6", len(calls))
	}
	system := calls[0].System[0].Text
	for _, want := range []string{
		"## Memory",
		"maya-autopay [fact] — Maya's bills on autopay",
		"no-prices [feedback] — No prices in posts",
		"TENANTNOTE xxxxxx",
		"TENANTNOTE x", // all six tenant notes, not the five newest
		// What a person wrote for the role is an instruction: in full,
		// with no get_memory needed.
		"## Standing Instructions",
		"(role:marketing) BODY-ROLE never post prices",
	} {
		if !strings.Contains(system, want) {
			t.Errorf("run prompt is missing %q", want)
		}
	}
	if strings.Count(system, "TENANTNOTE") != 6 {
		t.Errorf("the index should list every visible memory, got %d of 6 tenant notes", strings.Count(system, "TENANTNOTE"))
	}
	// "## Standing instructions" is the guidance on taking one from a
	// person, which a run has nobody to take from.
	// "triage-rules" is a note the agent left itself: kept out of a run
	// about one person, listed in a run about nobody (below).
	for _, not := range []string{"triage-rules", "BODY-RULES", "BODY-MAYA", "omar-autopay", "BODY-OMAR", "promo-voice", "BODY-PROMO",
		"## Remembered Facts", "## Standing instructions"} {
		if strings.Contains(system, not) {
			t.Errorf("run prompt should not contain %q", not)
		}
	}
	if got := requestText(t, calls[1]); !strings.Contains(got, "BODY-MAYA the guild invoice is on autopay") {
		t.Error("get_memory by name should return the body to the run")
	}
	for i, what := range map[int]string{3: "by id", 4: "by name"} {
		got := requestText(t, calls[i])
		if strings.Contains(got, "BODY-OMAR") || !strings.Contains(got, "no memory matches that") {
			t.Errorf("get_memory %s for another subject's memory should come back as not found", what)
		}
	}
	if got := requestText(t, calls[5]); !strings.Contains(got, "BODY-MAYA") || strings.Contains(got, "BODY-OMAR") {
		t.Error("search in a run about Maya should find her memory and not Omar's")
	}
	var agentID, subjectID *uuid.UUID
	var readAt any
	if err := w.pool.QueryRow(w.ctx, `SELECT agent_user_id, subject_user_id FROM memories WHERE tenant_id = $1 AND name = 'maya-receipts'`,
		w.tenant.ID).Scan(&agentID, &subjectID); err != nil {
		t.Fatalf("loading what the run saved: %v", err)
	}
	if agentID == nil || *agentID != a.UserID || subjectID == nil || *subjectID != w.maya.UserID {
		t.Errorf("agent_user save landed on agent=%v subject=%v, want this agent and Maya", agentID, subjectID)
	}
	_ = w.pool.QueryRow(w.ctx, `SELECT last_read_at FROM memories WHERE tenant_id = $1 AND name = 'maya-autopay'`, w.tenant.ID).Scan(&readAt)
	if readAt == nil {
		t.Error("the body read should have stamped last_read_at")
	}

	// Run 2: the same agent, a task about nobody.
	before := len(calls)
	w.assign("Tidy the shared inbox", a.UserID)
	w.llm.script(
		callTool("save_memory", map[string]any{"content": "x", "scope": "agent_user", "name": "nobody"}),
		callTool("get_memory", map[string]any{"name": "maya-autopay"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "tidied", "outcome": OutcomeDone}),
	)
	w.runDue()
	calls = w.llm.calls()[before:]
	if len(calls) != 3 {
		t.Fatalf("second run model calls = %d, want 3", len(calls))
	}
	system = calls[0].System[0].Text
	if !strings.Contains(system, "triage-rules") || strings.Contains(system, "maya-autopay") || strings.Contains(system, "maya-receipts") {
		t.Error("a run with no subject keeps the agent's own memory and loses every agent_user one")
	}
	if !strings.Contains(requestText(t, calls[1]), "this run has no subject user") {
		t.Error("saving agent_user memory in a run with no subject should be refused, saying why")
	}
	if got := requestText(t, calls[2]); strings.Contains(got, "BODY-MAYA") || !strings.Contains(got, "no memory matches that") {
		t.Error("a run with no subject must not read memory about Maya")
	}
}

// The agent-loop surface, as a person talking to Kit: the same four tools
// with scope, kind, name, description and expires_at.
func TestMemoryTools_KitChatSurface(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Inbox Triage")
	about := w.remember(w.agentAbout(a.UserID, w.maya), services.MemorySave{Scope: "agent_user", Name: "maya-autopay", Content: "BODY-MAYA autopay"})
	omars := w.remember(w.agentAbout(a.UserID, w.omar), services.MemorySave{Scope: "agent_user", Name: "omar-autopay", Content: "BODY-OMAR autopay"})

	svc := services.New(w.pool, nil, "", nil)
	chat := func(c *services.Caller, name string, args map[string]any) (string, error) {
		t.Helper()
		user, err := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, c.UserID)
		if err != nil || user == nil {
			t.Fatalf("loading user: %v", err)
		}
		input, _ := json.Marshal(args)
		ec := &tools.ExecContext{Ctx: w.ctx, Pool: w.pool, Slack: w.slack, Tenant: w.tenant, User: user, Svc: svc}
		res, err := tools.NewRegistry(w.ctx, c, false).ExecuteWithResult(ec, name, input)
		return res.Output, err
	}

	// Kit's own loop, for a person, is told how to take a standing
	// instruction (and has that person's instructions in view).
	mayaUser, err := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, w.maya.UserID)
	if err != nil || mayaUser == nil {
		t.Fatalf("loading Maya: %v", err)
	}
	if prompt := agent.BuildSystemPrompt(w.ctx, w.pool, "", w.tenant, mayaUser, nil); !strings.Contains(prompt, "## Standing instructions") ||
		!strings.Contains(prompt, `kind: "feedback"`) {
		t.Error("Kit's loop prompt for a person should carry the standing-instructions guidance")
	}

	// An end date a month out; the assertion below uses the same value.
	until := time.Now().UTC().AddDate(0, 1, 0).Format("2006-01-02")
	out, err := chat(w.maya, "save_memory", map[string]any{
		"content": "Never post prices.", "scope": roleMarketing, "kind": "feedback",
		"name": "no-prices", "description": "No prices in posts", "expires_at": until,
	})
	if err != nil || !strings.Contains(out, "remember") {
		t.Fatalf("save_memory with every field: out=%q err=%v", out, err)
	}
	out, err = chat(w.maya, "search_memories", map[string]any{"kind": "feedback", "scope": roleMarketing})
	if err != nil || !strings.Contains(out, "no-prices — No prices in posts: Never post prices.") || !strings.Contains(out, "expires "+until) {
		t.Errorf("listing feedback in the role: out=%q err=%v", out, err)
	}
	out, err = chat(w.maya, "search_memories", map[string]any{"scope": "agent_user"})
	if err != nil || !strings.Contains(out, "BODY-MAYA") || strings.Contains(out, "BODY-OMAR") {
		t.Errorf("what agents remember about Maya: out=%q err=%v", out, err)
	}
	if out, err = chat(w.maya, "get_memory", map[string]any{"memory_id": about.String()}); err != nil || !strings.Contains(out, "BODY-MAYA") {
		t.Errorf("Maya reading a memory about herself: out=%q err=%v", out, err)
	}
	for _, tool := range []string{"get_memory", "forget_memory"} {
		if _, err := chat(w.maya, tool, map[string]any{"memory_id": omars.String()}); err == nil || !strings.Contains(err.Error(), "no memory matches that") {
			t.Errorf("%s on a memory about Omar: err=%v, want not found", tool, err)
		}
	}
	if _, err := chat(w.maya, "save_memory", map[string]any{"memory_id": omars.String(), "content": "PWNED"}); err == nil {
		t.Error("Maya edited a memory about Omar")
	}
	if _, err := chat(w.maya, "save_memory", map[string]any{"memory_id": about.String(), "content": "BODY-MAYA edited by Maya"}); err != nil {
		t.Errorf("Maya editing a memory about herself: %v", err)
	}
	if _, err := chat(w.maya, "forget_memory", map[string]any{"memory_id": about.String()}); err != nil {
		t.Errorf("Maya forgetting a memory about herself: %v", err)
	}
	if got, _ := svc.Memories.Search(w.ctx, w.agentAbout(a.UserID, w.omar), services.MemoryQuery{Scope: "agent_user"}); len(got) != 1 || got[0].Content != "BODY-OMAR autopay" {
		t.Errorf("Omar's memory should be untouched, the agent now sees %+v", got)
	}
}
