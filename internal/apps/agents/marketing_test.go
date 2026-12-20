package agents

// The Marketing agent drafting event promos, end to end (docs/agent-swarm.md, section
// 8): a due promo item becomes a task, the Marketing drafts onto a card
// for the task's role, and approving the card marks the item done in code.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/events"
	// The Marketing is granted the poster tools, which exist only in a
	// binary that links the posters app, as cmd/kit does.
	_ "github.com/mrdon/kit/internal/apps/posters"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/services"
)

// promoWorld is a workspace with published events that each have one
// promotion due on a manual channel, and nobody set to draft them.
type promoWorld struct {
	*world
	ev      *events.Service
	channel *events.Channel
}

func newPromoWorld(t *testing.T) *promoWorld {
	t.Helper()
	w := newWorld(t)
	ev := events.Instance().Service()
	ch, err := ev.SaveChannel(w.ctx, w.tenant.ID, events.Channel{
		Name: "Town calendar", Mode: events.ChannelManual, SubmitURL: "https://town.example/submit",
		LeadTimeDays: 30, Active: true,
		Steps: []events.Step{{Key: "submit", Label: "Submit listing", Kind: events.StepOneshot}},
	})
	if err != nil {
		t.Fatalf("creating channel: %v", err)
	}
	return &promoWorld{world: w, ev: ev, channel: ch}
}

// event publishes a public event a week out: inside the channel's lead
// time, so its listing is due now.
func (p *promoWorld) event(title string) *events.Event {
	p.t.Helper()
	e, err := p.ev.Create(p.ctx, p.tenant.ID, events.CreateParams{
		Title: title, Summary: "SUMMARY-OF " + title,
		StartsAt:   time.Now().AddDate(0, 0, 7).Format("2006-01-02") + " 19:00",
		Visibility: events.VisibilityPublic,
	})
	if err != nil {
		p.t.Fatalf("creating event: %v", err)
	}
	if _, err := p.ev.Publish(p.ctx, p.tenant.ID, e.ID); err != nil {
		p.t.Fatalf("publishing event: %v", err)
	}
	return e
}

// item finds an event's promo item, or nil when it is not on the list.
func (p *promoWorld) item(e *events.Event) *events.PromoItem {
	p.t.Helper()
	items, err := p.ev.PromoList(p.ctx, p.tenant.ID)
	if err != nil {
		p.t.Fatalf("promo list: %v", err)
	}
	for i := range items {
		if items[i].EventID == e.ID {
			return &items[i]
		}
	}
	return nil
}

// sync runs the promo trigger's poll and returns how many tasks it opened.
func (p *promoWorld) sync() int {
	p.t.Helper()
	before := p.taskCount()
	if err := p.poll(events.TriggerPromoDue); err != nil {
		p.t.Fatalf("polling promo drafts: %v", err)
	}
	return p.taskCount() - before
}

func (p *promoWorld) taskCount() int {
	p.t.Helper()
	var n int
	if err := p.pool.QueryRow(p.ctx, `SELECT count(*) FROM app_tasks WHERE tenant_id = $1`, p.tenant.ID).Scan(&n); err != nil {
		p.t.Fatalf("counting tasks: %v", err)
	}
	return n
}

// marketingTools are what a Marketing agent needs for promos: read the event and
// its poster, and file a draft card. It can post nothing.
var marketingTools = []string{"get_event", "list_events", "list_posters", "get_poster", "create_decision"}

// makeMarketing creates an agent that drafts promo copy, in the
// marketing role, the way an admin sets one up (docs/agents.md).
func (p *promoWorld) makeMarketing() *AgentDetail {
	p.t.Helper()
	d, err := p.svc.CreateConfigured(p.ctx, p.admin, CreateInput{
		Name: "Marketing", Description: "You write promotional copy for this venue's events, one post at a time.",
		Model: "anthropic:sonnet",
	}, []string{roleMarketing}, marketingTools)
	if err != nil {
		p.t.Fatalf("creating the Marketing: %v", err)
	}
	return d
}

// marketing makes the Marketing agent and turns promo drafting on by binding
// the events.promo_due trigger to it.
func (p *promoWorld) marketing() *AgentDetail {
	p.t.Helper()
	p.makeMarketing()
	p.bind(events.TriggerPromoDue, "Marketing")
	d, err := p.svc.Get(p.ctx, p.admin, "Marketing")
	if err != nil {
		p.t.Fatalf("loading the Marketing: %v", err)
	}
	return d
}

func TestMarketing_AgentDoesNothingUntilABindingTurnsItOn(t *testing.T) {
	p := newPromoWorld(t)
	e := p.event("Trivia Night")

	// Nobody is set to draft: the list is worked by hand, as it always was.
	if n := p.sync(); n != 0 || p.taskCount() != 0 {
		t.Fatalf("with no Marketing binding the sync opened %d task(s) (%d in all)", n, p.taskCount())
	}
	if it := p.item(e); it == nil || it.State != events.PromoTodo {
		t.Fatalf("the item should be on the list as to-do: %+v", it)
	}

	// An agent exists, but no binding connects it: still nothing.
	d := p.makeMarketing()
	if n := p.sync(); n != 0 || p.taskCount() != 0 {
		t.Fatalf("an agent with no binding got %d task(s)", n)
	}
	if d.DefaultModel != "anthropic:sonnet" || !slices.Equal(d.Roles, []string{roleMarketing}) {
		t.Errorf("the Marketing: model %q roles %v", d.DefaultModel, d.Roles)
	}

	// The tool that used to set it is gone from both surfaces: the binding
	// decides now, and an agent's binding is made like any other.
	for _, a := range apps.All() {
		if a.Name() != "events" {
			continue
		}
		for _, m := range a.ToolMetas() {
			if m.Name == "events_promo_copywriter" {
				t.Error("events_promo_copywriter is still declared")
			}
		}
		for _, tool := range a.RegisterMCPTools(p.pool, services.New(p.pool, nil, "", nil)) {
			if tool.Tool.Name == "events_promo_copywriter" {
				t.Error("events_promo_copywriter is still an MCP tool")
			}
		}
	}
	if _, err := p.loopTool(p.admin, "events_promo_copywriter", map[string]any{"off": true}); err == nil {
		t.Error("the agent loop still runs events_promo_copywriter")
	}

	// A binding needs an agent that works in its role; the other kinds'
	// rules apply, and a person outside the role cannot make one.
	in := BindingInput{Kind: events.TriggerPromoDue, Agent: ptr("Marketing"), Role: ptr("kitchen")}
	if _, err := p.svc.CreateBinding(p.ctx, p.admin, in); err == nil || !strings.Contains(err.Error(), "role") {
		t.Errorf("a role the agent is not in should be refused: %v", err)
	}
	in.Role = ptr(roleMarketing)
	if _, err := p.svc.CreateBinding(p.ctx, p.omar, in); err == nil {
		t.Error("someone outside the role made a binding")
	}
	b := p.bind(events.TriggerPromoDue, "Marketing")
	if n := p.sync(); n != 1 {
		t.Fatalf("with a binding the poll opened %d task(s), want the one due item", n)
	}
	// Switched off, it opens nothing more; drafts already filed stay.
	if _, err := p.svc.UpdateBinding(p.ctx, p.admin, b.ID, BindingInput{Enabled: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	p.event("Cask Tapping")
	if n := p.sync(); n != 0 || p.taskCount() != 1 {
		t.Fatalf("turned off, the poll opened %d task(s)", n)
	}
}

func TestMarketing_RefusedBindingOpensNothing(t *testing.T) {
	p := newPromoWorld(t)
	p.event("Trivia Night")
	p.marketing()
	if _, err := p.svc.Update(p.ctx, p.admin, "Marketing", UpdateInput{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disabling the agent: %v", err)
	}
	if n := p.sync(); n != 0 || len(p.runs()) != 0 {
		t.Fatalf("a binding of a disabled agent opened %d task(s) and %d run(s)", n, len(p.runs()))
	}
	bs, _ := p.svc.ListBindings(p.ctx, p.admin, events.TriggerPromoDue, "")
	if len(bs) != 1 || bs[0].Status != bindingRefused || !strings.Contains(bs[0].LastError, "disabled") {
		t.Errorf("bindings = %+v, want one refused because the agent is disabled", bs)
	}
	// Back on, the due item is drafted: nothing was lost while it was refused.
	if _, err := p.svc.Update(p.ctx, p.admin, "Marketing", UpdateInput{Enabled: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if n := p.sync(); n != 1 {
		t.Errorf("after enabling the agent the poll opened %d task(s), want 1", n)
	}
}

func TestMarketing_DueItemBecomesADraftAndApprovalMarksItDone(t *testing.T) {
	p := newPromoWorld(t)
	p.withKeys()
	noUnstamped := llmkeystest.WatchUnstamped(t)
	approved, declined := p.event("Trivia Night"), p.event("Cask Tapping")
	cw := p.marketing()

	if n := p.sync(); n != 2 {
		t.Fatalf("the sync opened %d task(s), want one per due item (2)", n)
	}
	// The next sync finds them there and opens nothing.
	if n := p.sync(); n != 0 || p.taskCount() != 2 {
		t.Fatalf("a second sync opened %d more (now %d tasks), want none", n, p.taskCount())
	}
	runs := p.runs()
	if len(runs) != 2 || runs[0].Trigger != TriggerCode || runs[0].AgentUserID != cw.UserID || runs[0].OnBehalfOf != nil {
		t.Fatalf("runs = %+v, want two code-triggered runs for the Marketing with no subject", runs)
	}

	// Each run reads its event and files its draft. The model tries to
	// send the card elsewhere and to choose what the answers are.
	p.routeScripts(
		scriptFor{"Draft Town calendar copy: Trivia Night", []anthropic.Response{
			callTool("get_event", map[string]any{"event_id": approved.ID.String()}),
			callTool("create_decision", map[string]any{
				"title": "Trivia Night for Town calendar", "context": "DRAFT-COPY: Trivia is back.",
				"role_scopes": []any{"kitchen"},
				"options": []any{
					map[string]any{"option_id": "decline", "label": "Yes, post it"},
					map[string]any{"option_id": "x", "label": "Whatever"},
				},
			}),
			callTool(toolFinishTaskRun, map[string]any{"summary": "Drafted the trivia listing.", "outcome": OutcomeDone}),
		}},
		scriptFor{"Draft Town calendar copy: Cask Tapping", []anthropic.Response{
			callTool("create_decision", map[string]any{
				"title": "Cask Tapping for Town calendar", "context": "DRAFT-COPY: A new cask.",
				"options": []any{map[string]any{"option_id": "approve", "label": "Approve"}},
			}),
			callTool(toolFinishTaskRun, map[string]any{"summary": "Drafted the cask listing.", "outcome": OutcomeDone}),
		}},
	)
	for range 4 {
		p.runDue()
	}
	for _, r := range p.runs() {
		if r.Status != StatusCompleted || r.KeySource != "tenant" {
			t.Fatalf("run: status %q error %q key %q, want completed on the tenant's key", r.Status, r.Error, r.KeySource)
		}
	}
	first := requestText(t, p.llm.calls()[0])
	for _, want := range []string{"You are Marketing", "promotional copy", "Town calendar", "https://town.example/submit", "Submit listing"} {
		if !strings.Contains(first, want) {
			t.Errorf("the run's prompt is missing %q", want)
		}
	}

	pending := p.pendingCards()
	if len(pending) != 2 {
		t.Fatalf("pending cards = %d, want 2", len(pending))
	}
	byTitle := map[string]pendingCard{}
	for _, c := range pending {
		byTitle[c.Title] = c
		if !slices.Equal(c.Roles, []string{roleMarketing}) || c.SessionID != nil {
			t.Errorf("card %q: roles %v session %v; want the task's role and nothing to resume", c.Title, c.Roles, c.SessionID)
		}
	}
	cardSvc := cards.ServiceForGating()
	trivia, cask := byTitle["Trivia Night for Town calendar"], byTitle["Cask Tapping for Town calendar"]
	full, err := cardSvc.Get(p.ctx, p.maya, trivia.ID)
	if err != nil {
		t.Fatalf("Maya opening the draft: %v", err)
	}
	if !strings.Contains(full.Body, "DRAFT-COPY: Trivia is back.") {
		t.Errorf("the card should carry the draft: %q", full.Body)
	}
	var ids []string
	for _, o := range full.Decision.Options {
		ids = append(ids, o.OptionID)
		if o.ToolName != "" {
			t.Errorf("option %q carries a tool (%s); a drafted card must not", o.OptionID, o.ToolName)
		}
	}
	if !slices.Equal(ids, []string{"approve", "decline"}) {
		t.Fatalf("the card's choices are %v, want the two Kit fixes, whatever the model wrote", ids)
	}
	// Someone outside the role can neither see nor answer it.
	if _, err := cardSvc.ResolveDecision(p.ctx, p.omar, trivia.ID, "approve", noDM{}); err == nil {
		t.Fatal("someone outside the task's role approved the draft")
	}

	calls := len(p.llm.calls())
	if _, err := cardSvc.ResolveDecision(p.ctx, p.maya, trivia.ID, "approve", noDM{}); err != nil {
		t.Fatalf("approving: %v", err)
	}
	if _, err := cardSvc.ResolveDecision(p.ctx, p.maya, cask.ID, "decline", noDM{}); err != nil {
		t.Fatalf("declining: %v", err)
	}
	for range 2 {
		p.runDue()
	}
	if n := len(p.llm.calls()) - calls; n != 0 {
		t.Errorf("answering the cards made %d model call(s); the item is marked in code", n)
	}
	if it := p.item(approved); it == nil || it.State != events.PromoDone {
		t.Errorf("the approved item should be done: %+v", it)
	}
	if it := p.item(declined); it == nil || it.State != events.PromoTodo {
		t.Errorf("the declined item should still be due: %+v", it)
	}
	// Still no new task for the declined item, and none for the done one.
	if n := p.sync(); n != 0 || p.taskCount() != 2 {
		t.Errorf("after the answers a sync opened %d more task(s) (now %d)", n, p.taskCount())
	}
	// The answer is on the task for whoever reads it next.
	var triviaTask uuid.UUID
	if err := p.pool.QueryRow(p.ctx, `SELECT task_id FROM app_event_promo_drafts WHERE tenant_id = $1 AND event_id = $2`,
		p.tenant.ID, approved.ID).Scan(&triviaTask); err != nil {
		t.Fatalf("the draft task's link to its promo item: %v", err)
	}
	tk, evs := p.taskNow(triviaTask)
	if tk.Status != "done" || !slices.ContainsFunc(evs, func(e task.TaskEvent) bool { return strings.Contains(e.Content, "Approve and mark done") }) {
		t.Errorf("the task should be done with the answer in its log: status %q", tk.Status)
	}
	noUnstamped()
}

func TestPromoDue_OnlyOneBindingPerWorkspace(t *testing.T) {
	p := newPromoWorld(t)
	p.agent("Marketing")
	p.agent("Second")
	first := p.bind(events.TriggerPromoDue, "Marketing")
	args := map[string]any{"kind": events.TriggerPromoDue, "agent": "Second", "role": roleMarketing}
	if out, isErr := p.mcp(p.admin, toolCreateBinding, args); !isErr || !strings.Contains(out, "only one") {
		t.Errorf("a second binding over MCP: %q (error %v)", out, isErr)
	}
	if _, err := p.loopTool(p.admin, toolCreateBinding, args); err == nil || !strings.Contains(err.Error(), "only one") {
		t.Errorf("a second binding in the agent loop: %v", err)
	}
	if bs, _ := p.svc.ListBindings(p.ctx, p.admin, events.TriggerPromoDue, ""); len(bs) != 1 {
		t.Errorf("bindings = %d, want 1", len(bs))
	}
	if err := p.svc.DeleteBinding(p.ctx, p.admin, first.ID); err != nil {
		t.Fatal(err)
	}
	p.bind(events.TriggerPromoDue, "Second") // once the first is gone, another can be made
}
