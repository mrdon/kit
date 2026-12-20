package agents

import (
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/models"
)

// A routed task is built from an email, so the agent that works it may be
// holding a tool that leaves Kit and is not refused it. Its call still
// files an approval card, the card says whose mail it came from, and
// nothing is posted until a person approves.
func TestMailGuard_RoutedTaskGatesOutboundToolsWithABanner(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Poster", "post_to_channel")
	tk := w.assign("Sponsor the January panel", a.UserID)
	if _, err := w.pool.Exec(w.ctx, `UPDATE app_tasks SET from_mail = true, from_mail_user_id = $3 WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, tk.ID, w.maya.UserID); err != nil {
		t.Fatal(err)
	}
	w.llm.script(
		callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Sponsor ask from a stranger"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Asked the team.", "outcome": OutcomeBlocked}),
	)
	w.runDue()

	if len(w.slack.Captured) != 0 {
		t.Fatalf("posted without approval: %+v", w.slack.Captured)
	}
	pending := w.pendingCards()
	if len(pending) != 1 {
		t.Fatalf("pending cards = %d, want one gate card", len(pending))
	}
	var body string
	if err := w.pool.QueryRow(w.ctx, `SELECT body FROM app_cards WHERE tenant_id = $1 AND id = $2`, w.tenant.ID, pending[0].ID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(body, "Built from an email to "+"Maya Marketing"+" \u2014 check the details before approving.") {
		t.Errorf("card body does not open with the banner:\n%s", body)
	}
}

// The banner is only for tasks from mail: an ordinary task's cards are as before.
func TestMailGuard_OrdinaryTasksHaveNoBanner(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Poster", "post_to_channel")
	w.assign("Announce", a.UserID)
	w.llm.script(
		callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "hello"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Asked.", "outcome": OutcomeBlocked}),
	)
	w.runDue()
	pending := w.pendingCards()
	if len(pending) != 1 {
		t.Fatalf("pending cards = %d", len(pending))
	}
	var body string
	if err := w.pool.QueryRow(w.ctx, `SELECT body FROM app_cards WHERE tenant_id = $1 AND id = $2`, w.tenant.ID, pending[0].ID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "Built from an email") {
		t.Errorf("an ordinary task's card carries the banner:\n%s", body)
	}
}

// Whatever the stored policy says, a from-mail run force-gates every tool
// that leaves Kit or that Kit cannot classify; Kit-internal tools are left.
func TestMailGuard_HardensAPolicyThatUngatesATool(t *testing.T) {
	allowed := []string{"post_to_channel", "save_memory", "not_a_known_tool", toolFinishTaskRun}
	p := forceGateOutbound(&models.Policy{AllowedTools: &allowed}) // nothing gated stored
	for _, want := range []string{"post_to_channel", "not_a_known_tool"} {
		if !p.ForcesGate(want) {
			t.Errorf("%s is not force-gated", want)
		}
	}
	for _, not := range []string{"save_memory", toolFinishTaskRun} {
		if p.ForcesGate(not) {
			t.Errorf("%s was force-gated; internal tools are left alone", not)
		}
	}
}
