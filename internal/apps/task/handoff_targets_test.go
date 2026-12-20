package task

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/services"
)

// A person manages only their own list, and adds only an agent they could
// assign a task to themselves. The same on the agent tools and over MCP:
// both call handoffToolText.
func TestHandoffList_PeopleManageOnlyTheirOwn(t *testing.T) {
	w := newRouteWorld(t)
	ctx := context.Background()
	alice, bob := w.caller(t, w.alice), w.caller(t, w.bob)

	// Not assignable by Alice: an agent in a role she is not in; one that is off.
	if _, err := w.svc.AddHandoffTarget(ctx, alice, "Ops Bot"); !errors.Is(err, ErrHandoffNotAssignable) {
		t.Errorf("adding an agent in another role: %v", err)
	}
	if _, err := w.svc.AddHandoffTarget(ctx, alice, "Nobody"); !errors.Is(err, ErrHandoffNoSuchAgent) {
		t.Errorf("adding no agent: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `UPDATE agent_profiles SET enabled = false WHERE tenant_id = $1 AND user_id = $2`, w.tenant.ID, w.mkt.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.AddHandoffTarget(ctx, alice, "Marketing Bot"); !errors.Is(err, ErrHandoffNotAssignable) {
		t.Errorf("adding a disabled agent: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `UPDATE agent_profiles SET enabled = true WHERE tenant_id = $1 AND user_id = $2`, w.tenant.ID, w.mkt.ID); err != nil {
		t.Fatal(err)
	}
	// The one she can: by name, and again (a no-op).
	for range 2 {
		if _, err := w.svc.AddHandoffTarget(ctx, alice, "marketing bot"); err != nil {
			t.Fatalf("adding Marketing Bot: %v", err)
		}
	}
	// Bob's list is his own: empty, and he cannot remove Alice's entry.
	if list, err := w.svc.ListHandoffTargets(ctx, bob); err != nil || len(list) != 0 {
		t.Errorf("Bob's list = %+v %v", list, err)
	}
	if _, err := w.svc.RemoveHandoffTarget(ctx, bob, "Marketing Bot"); !errors.Is(err, ErrHandoffNoSuchAgent) {
		t.Errorf("Bob removing Alice's entry: %v", err)
	}
	if list, _ := w.svc.ListHandoffTargets(ctx, alice); len(list) != 1 || !list[0].Assignable || list[0].Role != "marketing" {
		t.Errorf("Alice's list = %+v", list)
	}
	// An admin edits only their own list as well: admins have no say over Alice's.
	admin := w.caller(t, w.admin)
	if list, _ := w.svc.ListHandoffTargets(ctx, admin); len(list) != 0 {
		t.Errorf("an admin sees %+v as their list", list)
	}

	// Agents, devices and the widget are refused every tool.
	agent := *w.run
	device := &services.Caller{Kind: services.CallerDevice, TenantID: w.tenant.ID}
	for who, c := range map[string]*services.Caller{"an agent": &agent, "an agent with no subject": {TenantID: w.tenant.ID, UserID: w.triage.ID, AgentUser: true}, "a device": device} {
		for _, tool := range []string{toolListHandoff, toolAddHandoff, toolRemoveHandoff} {
			text, refused, err := handoffToolText(ctx, w.svc, c, tool, "Marketing Bot")
			if err != nil || !refused || !strings.Contains(text, "only they can") {
				t.Errorf("%s calling %s: %q refused=%v err=%v", who, tool, text, refused, err)
			}
		}
	}
	if list, _ := w.svc.ListHandoffTargets(ctx, alice); len(list) != 1 {
		t.Errorf("an agent changed Alice's list: %+v", list)
	}
	// And through the tool, a person's remove works and says so.
	text, refused, err := handoffToolText(ctx, w.svc, alice, toolRemoveHandoff, "Marketing Bot")
	if err != nil || refused || !strings.HasPrefix(text, "Removed Marketing Bot") {
		t.Errorf("remove = %q %v %v", text, refused, err)
	}
	if out := FormatHandoffTargets(nil); !strings.Contains(out, "empty") {
		t.Errorf("empty list reads %q", out)
	}
}

// Both surfaces register the four tools.
func TestHandoffTools_OnBothSurfaces(t *testing.T) {
	for _, name := range []string{toolListHandoff, toolAddHandoff, toolRemoveHandoff, toolRouteTask} {
		if taskAgentHandler(name, nil) == nil {
			t.Errorf("no agent handler for %s", name)
		}
		if taskMCPHandler(name, nil) == nil {
			t.Errorf("no MCP handler for %s", name)
		}
		found := false
		for _, m := range taskTools {
			found = found || m.Name == name
		}
		if !found {
			t.Errorf("%s has no tool meta", name)
		}
	}
}
