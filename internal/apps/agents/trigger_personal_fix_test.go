package agents

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/task"
)

// openPersonal opens a personal task about Maya through a fake personal
// kind bound to the agent, Maya having opted in.
func openPersonal(t *testing.T, w *world, agent string) (uuid.UUID, *TriggerBinding) {
	t.Helper()
	f := registerFake(t, func(k *agenthooks.TriggerKind) { k.Personal = true; k.SetsSubject = true })
	b := w.bind(f.name, agent)
	if _, err := w.svc.SetOptin(w.ctx, w.maya, b.ID, true); err != nil {
		t.Fatalf("opt in: %v", err)
	}
	var id uuid.UUID
	f.onPoll = func(ctx context.Context, in agenthooks.PollInput) error {
		p := w.maya.UserID
		o, err := in.Open(ctx, agenthooks.TaskSpec{Title: "Mail", DedupKey: "m", Subject: &p})
		id = o.TaskID
		return err
	}
	if err := w.poll(f.name); err != nil || id == uuid.Nil {
		t.Fatalf("poll: %v", err)
	}
	return id, b
}

// A run about one person's private data posts nowhere (no reply tool, no
// home channel), and the approval card it files goes to that person.
func TestPersonalRun_PostsNowhereAndItsCardGoesToThePerson(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Helper", "post_to_channel")
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{HomeChannel: ptr("C0HOME")}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.SetRoles(w.ctx, w.admin, a.Name, nil); err != nil {
		t.Fatal(err)
	}
	openPersonal(t, w, a.Name)
	w.llm.script(callTool("post_to_channel", map[string]any{"channel": "C0X", "text": "hi"}))
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusWaitingDecision {
		t.Fatalf("run = %s / %q, want parked on its approval card (not refused)", run.Status, run.Error)
	}
	if offered := toolsOffered(w.llm.calls()[0]); slices.Contains(offered, toolReplyInThread) {
		t.Errorf("a personal run was offered %s: %v", toolReplyInThread, offered)
	}
	if len(w.slack.Captured) != 0 {
		t.Errorf("a personal run posted to Slack: %+v", w.slack.Captured)
	}
	var channel string
	if err := w.pool.QueryRow(w.ctx, `SELECT COALESCE(channel_id, '') FROM jobs WHERE tenant_id = $1 AND id = $2`, w.tenant.ID, *run.JobID).Scan(&channel); err != nil || channel != "" {
		t.Errorf("the run's job channel = %q (%v), want none", channel, err)
	}
	var users []uuid.UUID
	var roles int
	if err := w.pool.QueryRow(w.ctx, `
		SELECT COALESCE(array_agg(s.user_id) FILTER (WHERE s.user_id IS NOT NULL), '{}'), count(*) FILTER (WHERE s.role_id IS NOT NULL)
		FROM app_cards c JOIN app_card_scopes cs ON cs.card_id = c.id AND cs.tenant_id = c.tenant_id
		JOIN scopes s ON s.id = cs.scope_id AND s.tenant_id = cs.tenant_id
		WHERE c.tenant_id = $1 AND c.state = 'pending'`, w.tenant.ID).Scan(&users, &roles); err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 || users[0] != w.maya.UserID || roles != 0 {
		t.Fatalf("the card is scoped to users %v and %d roles, want Maya alone", users, roles)
	}
	if _, err := cards.ServiceForGating().ResolveDecision(w.ctx, w.omar, w.pendingCards()[0].ID, "approve", nil); err == nil {
		t.Error("someone else approved the person's card")
	}
}

// A personal task can be handed only to an agent the person opted in to.
func TestPersonalTask_CanBeHandedOnlyToAnAgentThePersonOptedInTo(t *testing.T) {
	w := newWorld(t)
	a, other := w.agent("Helper"), w.agent("Stranger")
	id, _ := openPersonal(t, w, a.Name)
	ts := task.Service()
	if _, err := ts.Update(w.ctx, w.maya, id, task.UpdateInput{NewAssigneeUserID: &other.UserID}); err == nil ||
		!strings.Contains(err.Error(), "opted in") {
		t.Errorf("handing the task to an agent the person never opted in to: %v", err)
	}
	if _, err := ts.Update(w.ctx, w.admin, id, task.UpdateInput{NewAssigneeUserID: &other.UserID}); err == nil {
		t.Error("an admin handed a personal task to an unrelated agent")
	}
	if _, err := ts.Update(w.ctx, w.maya, id, task.UpdateInput{NewAssigneeUserID: &w.maya.UserID}); err != nil {
		t.Fatalf("taking it herself: %v", err)
	}
	if _, err := ts.Update(w.ctx, w.maya, id, task.UpdateInput{NewAssigneeUserID: &a.UserID}); err != nil {
		t.Errorf("handing it back to the bound agent: %v", err)
	}
}
