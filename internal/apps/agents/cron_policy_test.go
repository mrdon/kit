package agents

import (
	"slices"
	"testing"
	"time"
)

// What a scheduled run may reach is decided when it starts, from the run
// itself. It used to be read back only from the policy stored on its job
// row, so anything that rewrote that row could hand a run about one
// person a tool that leaves Kit.
func TestCron_ARunAboutAPersonGetsNoExternalToolWhateverItsJobRowSays(t *testing.T) {
	w := newWorld(t)
	noStartDelay(t)
	w.people("test_people", w.maya)
	w.agent("Sorter", "post_to_channel", "list_tasks")
	s := w.schedule("Sorter", "Sort what is new.", "test_people")

	w.makeDue(s.ID, time.Minute)
	w.runDue() // the fire: queues one run about Maya
	runs := w.runs()
	if len(runs) != 1 || runs[0].Status != StatusQueued {
		t.Fatalf("setup: after the fire, runs = %+v, want one queued", runs)
	}
	tag, err := w.pool.Exec(w.ctx, `
		UPDATE jobs SET config = jsonb_set(config, '{policy,allowed_tools}',
			(config->'policy'->'allowed_tools') || '["post_to_channel"]'::jsonb)
		WHERE tenant_id = $1 AND job_type = 'agent_task' AND config->>'run_id' = $2`,
		w.tenant.ID, runs[0].ID.String())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("rewriting the run's stored policy: %v (%d rows)", err, tag.RowsAffected())
	}
	w.llm.script(finishOnly("sorted"))
	before := len(w.llm.calls())
	w.runDue()
	calls := w.llm.calls()[before:]
	if len(calls) != 1 {
		t.Fatalf("the run made %d model calls, want 1", len(calls))
	}
	offered := toolsOffered(calls[0])
	if slices.Contains(offered, "post_to_channel") {
		t.Errorf("a run about Maya was offered post_to_channel: %v", offered)
	}
	if !slices.Contains(offered, "list_tasks") {
		t.Errorf("the run lost a tool it should have: %v", offered)
	}
}
