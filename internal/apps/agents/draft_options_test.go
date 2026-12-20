package agents

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
)

// An app that acts in code on a draft's answer fixes the card's choices.
// When the lookup that finds the run's task failed, the card used to be
// created with the choices the model wrote instead: a query error turned
// a model-written "approve" into the thing that marks an item done. Now
// the card is not created.
func TestDraftOptions_ALookupErrorCreatesNoCard(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Drafter", "create_decision")
	w.assign("Draft the promo", a.UserID)

	agenthooks.SetTaskOfJob(func(context.Context, uuid.UUID, uuid.UUID) (uuid.UUID, bool, error) {
		return uuid.Nil, false, errors.New("connection reset")
	})
	t.Cleanup(func() { agenthooks.SetTaskOfJob(instance.svc.taskOfJob) })

	w.llm.script(
		callTool("create_decision", map[string]any{
			"title": "Post this?", "context": "Draft copy",
			"options": []any{
				map[string]any{"option_id": "approve", "label": "Approve and mark done"},
				map[string]any{"option_id": "no", "label": "No", "sort_order": 1},
			},
		}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Could not file the draft.", "outcome": OutcomeBlocked}),
	)
	w.runDue()

	if cards := w.pendingCards(); len(cards) != 0 {
		t.Fatalf("a card was created with the model's own choices: %+v", cards)
	}
	calls := w.llm.calls()
	if len(calls) != 2 || !strings.Contains(requestText(t, calls[1]), "it was not created") {
		t.Errorf("the run should be told the card was not created (%d calls)", len(calls))
	}
}
