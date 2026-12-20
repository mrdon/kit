package events

// The promo copywriter: an agent that drafts the copy for a due promo
// item. Which agent does it, and for which role, is a trigger binding of
// the events.promo_due kind (promo_drafts.go): with no binding the promo
// list is worked by hand exactly as before.
//
// The events app never imports the agents app. It opens tasks through the
// trigger kind's Open and hears the answer to a draft through agenthooks,
// so everything here still works (as a no-op) with no agents app at all.

import (
	"strings"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
)

// BuiltinCopywriter is the kind add_builtin_agent knows the Copywriter by.
const BuiltinCopywriter = "copywriter"

func init() {
	agenthooks.RegisterBuiltin(agenthooks.Builtin{
		Kind:    BuiltinCopywriter,
		Name:    "Copywriter",
		Summary: "Drafts the copy for each promotion that comes due, onto a card for approval.",
		Charter: strings.TrimSpace(mustRender("system_charter_copywriter.tmpl", nil)),
		Model:   "anthropic:sonnet",
		Tools:   []string{"get_event", "list_events", "list_posters", "get_poster", "create_decision"},
		// It is handed tasks, and a task lives in a role.
		NeedsRole: true,
		NextStep: "to have {agent} draft promo copy, call create_trigger_binding with kind=\"" + TriggerPromoDue + "\", agent=\"{agent}\" " +
			"and a role it works in: that role's people approve the drafts. It drafts a post onto a card for each promo item as it " +
			"comes due; approving the card marks the item done, declining leaves it due. To stop, switch the binding off or delete it.",
	})
}
