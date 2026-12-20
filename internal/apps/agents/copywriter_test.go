package agents

// The events promo copywriter, end to end (docs/agent-swarm.md, section
// 8): a due promo item becomes a task, the Copywriter drafts onto a card
// for the task's role, and approving the card marks the item done in code.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/events"
	// The Copywriter is granted the poster tools, which exist only in a
	// binary that links the posters app, as cmd/kit does.
	_ "github.com/mrdon/kit/internal/apps/posters"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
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

func (p *promoWorld) sync() int {
	p.t.Helper()
	n, err := p.ev.SyncPromoDrafts(p.ctx, p.tenant.ID)
	if err != nil {
		p.t.Fatalf("syncing promo drafts: %v", err)
	}
	return n
}

func (p *promoWorld) taskCount() int {
	p.t.Helper()
	var n int
	if err := p.pool.QueryRow(p.ctx, `SELECT count(*) FROM app_tasks WHERE tenant_id = $1`, p.tenant.ID).Scan(&n); err != nil {
		p.t.Fatalf("counting tasks: %v", err)
	}
	return n
}

// copywriter makes the built-in Copywriter in the marketing role and
// turns promo drafting on, both through the admin tools.
func (p *promoWorld) copywriter() *AgentDetail {
	p.t.Helper()
	out := p.mustMCP(p.admin, toolAddBuiltin, map[string]any{"kind": events.BuiltinCopywriter, "roles": []any{roleMarketing}})
	if !strings.Contains(out, "events_promo_copywriter") || !strings.Contains(out, "not doing anything yet") {
		p.t.Fatalf("add_builtin_agent should say how to turn it on: %s", out)
	}
	if out, isErr := p.appMCP("events", p.admin, "events_promo_copywriter", map[string]any{"agent": "Copywriter", "role": roleMarketing}); isErr || !strings.Contains(out, "now drafts promo copy") {
		p.t.Fatalf("turning promo drafting on: %s", out)
	}
	d, err := p.svc.Get(p.ctx, p.admin, "Copywriter")
	if err != nil {
		p.t.Fatalf("loading the Copywriter: %v", err)
	}
	return d
}

func TestCopywriter_BuiltinIsMadeInOneStepAndOffUntilTurnedOn(t *testing.T) {
	p := newPromoWorld(t)
	e := p.event("Trivia Night")

	// Nobody is set to draft: the list is worked by hand, as it always was.
	if n := p.sync(); n != 0 || p.taskCount() != 0 {
		t.Fatalf("with no copywriter set the sync opened %d task(s) (%d in all)", n, p.taskCount())
	}
	if it := p.item(e); it == nil || it.State != events.PromoTodo {
		t.Fatalf("the item should be on the list as to-do: %+v", it)
	}

	if out := p.mustMCP(p.admin, toolAddBuiltin, map[string]any{}); !strings.Contains(out, "copywriter:") {
		t.Errorf("add_builtin_agent with no kind should list the kinds: %s", out)
	}
	if out, isErr := p.mcp(p.admin, toolAddBuiltin, map[string]any{"kind": "copywriter"}); !isErr || !strings.Contains(out, "pass roles") {
		t.Errorf("a copywriter with no role should be refused: %s", out)
	}
	if out, isErr := p.mcp(p.maya, toolAddBuiltin, map[string]any{"kind": "copywriter", "roles": []any{roleMarketing}}); !isErr {
		t.Errorf("a non-admin made a built-in agent: %s", out)
	}
	if list, _ := p.svc.List(p.ctx, p.admin); len(list) != 0 {
		t.Fatalf("refused calls left %d agent(s) behind", len(list))
	}

	// Made, but still off: making the agent does not start the work.
	out, err := p.loopTool(p.admin, toolAddBuiltin, map[string]any{"kind": "copywriter", "roles": []any{roleMarketing}})
	if err != nil || !strings.Contains(out, "Created Copywriter") {
		t.Fatalf("add_builtin_agent in the loop: %q, %v", out, err)
	}
	d, err := p.svc.Get(p.ctx, p.admin, "Copywriter")
	if err != nil {
		t.Fatal(err)
	}
	if d.DefaultModel != "anthropic:sonnet" || !slices.Equal(d.Roles, []string{roleMarketing}) ||
		!strings.Contains(d.Description, "promotional copy") {
		t.Errorf("the Copywriter: model %q roles %v charter %.40q", d.DefaultModel, d.Roles, d.Description)
	}
	for _, tool := range []string{"get_event", "get_poster", "list_posters", "create_decision"} {
		if !slices.Contains(d.Granted, tool) {
			t.Errorf("the Copywriter was not granted %s: %v", tool, d.Granted)
		}
	}
	if n := p.sync(); n != 0 || p.taskCount() != 0 {
		t.Fatalf("an agent that exists but is not set as the copywriter got %d task(s)", n)
	}

	// The setting, on both surfaces, admin only, and reversible.
	set := map[string]any{"agent": "copywriter", "role": roleMarketing}
	if out, _ := p.appMCP("events", p.maya, "events_promo_copywriter", set); !strings.Contains(out, "Only admins") {
		t.Errorf("a non-admin changed the copywriter: %s", out)
	}
	if out, _ := p.appMCP("events", p.admin, "events_promo_copywriter", map[string]any{"agent": "Copywriter", "role": "kitchen"}); !strings.Contains(out, "does not work in") {
		t.Errorf("a role the agent is not in should be refused: %s", out)
	}
	if out, err := p.loopTool(p.admin, "events_promo_copywriter", set); err != nil || !strings.Contains(out, "now drafts promo copy") {
		t.Fatalf("turning it on in the loop: %q, %v", out, err)
	}
	if out, _ := p.appMCP("events", p.admin, "events_promo_copywriter", map[string]any{}); !strings.Contains(out, "drafted by Copywriter") {
		t.Errorf("the status should name the agent: %s", out)
	}
	if out, _ := p.appMCP("events", p.admin, "events_promo_copywriter", map[string]any{"off": true}); !strings.Contains(out, "is off") {
		t.Errorf("turning it off: %s", out)
	}
	if n := p.sync(); n != 0 || p.taskCount() != 0 {
		t.Fatalf("turned off again, the sync still opened %d task(s)", n)
	}
}

func TestCopywriter_DueItemBecomesADraftAndApprovalMarksItDone(t *testing.T) {
	p := newPromoWorld(t)
	p.withKeys()
	noUnstamped := llmkeystest.WatchUnstamped(t)
	approved, declined := p.event("Trivia Night"), p.event("Cask Tapping")
	cw := p.copywriter()

	if n := p.sync(); n != 2 {
		t.Fatalf("the sync opened %d task(s), want one per due item (2)", n)
	}
	// The next sync finds them there and opens nothing.
	if n := p.sync(); n != 0 || p.taskCount() != 2 {
		t.Fatalf("a second sync opened %d more (now %d tasks), want none", n, p.taskCount())
	}
	runs := p.runs()
	if len(runs) != 2 || runs[0].Trigger != TriggerCode || runs[0].AgentUserID != cw.UserID || runs[0].OnBehalfOf != nil {
		t.Fatalf("runs = %+v, want two code-triggered runs for the Copywriter with no subject", runs)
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
	for _, want := range []string{"You are Copywriter", "promotional copy", "Town calendar", "https://town.example/submit", "Submit listing"} {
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
