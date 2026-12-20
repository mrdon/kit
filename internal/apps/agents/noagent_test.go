package agents

// A workspace that never creates an agent must see nothing of this app:
// no reactions on people's messages, no new way for a task write to fail.

import (
	"slices"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/apps/task"
)

// A task a person asked Kit for in Slack and a person finished is not an
// agent's work: closing it leaves the message that asked untouched.
func TestHumanTaskClosedFromSlackGetsNoReactions(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	for _, closeIt := range []func(*task.Task) (*task.Task, error){
		func(tk *task.Task) (*task.Task, error) { return task.Service().Complete(w.ctx, w.maya, tk.ID) },
		func(tk *task.Task) (*task.Task, error) { return task.Service().Cancel(w.ctx, w.maya, tk.ID, "") },
	} {
		tk, err := task.Service().Create(w.ctx, w.maya, task.CreateInput{
			Title: "Order napkins", RoleName: roleMarketing, AssigneeUserID: &w.maya.UserID,
			OriginSlackChannel: askedChannel, OriginSlackThreadTS: askedTS, OriginSlackMessageTS: askedTS,
		})
		if err != nil {
			t.Fatalf("creating task: %v", err)
		}
		if _, err := closeIt(tk); err != nil {
			t.Fatalf("closing task: %v", err)
		}
	}
	w.svc.WaitBackground()
	if calls := api.all(); len(calls) != 0 {
		t.Errorf("closing a person's task called Slack: %+v", calls)
	}
}

// Closing an agent's task still updates the reactions, but after the
// request has answered: a slow Slack does not hold up complete/cancel.
func TestClosingAnAgentsTaskReactsOffTheRequestPath(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	a := w.agent("Copywriter")
	tk := w.askedInSlack("Trivia post", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, finish(OutcomeBlocked, "Which night is trivia?")))
	w.runDue()
	if log := api.reactionLog(askedChannel, askedTS); !slices.Equal(log, []string{"+eyes", "-eyes", "+warning"}) {
		t.Fatalf("reactions after a blocked run = %v", log)
	}

	hold := make(chan struct{})
	api.mu.Lock()
	api.hold = hold
	api.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := task.Service().Complete(w.ctx, w.maya, tk.ID)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("completing: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("completing the task waited for Slack")
	}
	close(hold)
	if on := api.reactionsOn(askedChannel, askedTS); len(on) != 1 || !on[reactionDone] {
		t.Errorf("reactions after a person completed the agent's task = %v, want the check mark", on)
	}
}

// Handing a task from one person to another has nothing to do with
// agents, so it must not depend on the task's scope being a role scope.
func TestReassignBetweenPeopleOnANonRoleScope(t *testing.T) {
	w := newWorld(t)
	tk, err := task.Service().Create(w.ctx, w.maya, task.CreateInput{
		Title: "Order napkins", RoleName: roleMarketing, AssigneeUserID: &w.maya.UserID,
	})
	if err != nil {
		t.Fatalf("creating task: %v", err)
	}
	// A legacy task on the tenant-wide scope, which has no role.
	var scopeID string
	if err := w.pool.QueryRow(w.ctx, `
		INSERT INTO scopes (tenant_id) VALUES ($1)
		ON CONFLICT (tenant_id) WHERE role_id IS NULL AND user_id IS NULL DO UPDATE SET tenant_id = EXCLUDED.tenant_id
		RETURNING id`, w.tenant.ID).Scan(&scopeID); err != nil {
		t.Fatalf("tenant scope: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx,
		`UPDATE app_tasks SET scope_id = $3 WHERE tenant_id = $1 AND id = $2`, w.tenant.ID, tk.ID, scopeID); err != nil {
		t.Fatalf("moving task to a non-role scope: %v", err)
	}
	got, err := task.Service().Update(w.ctx, w.admin, tk.ID, task.UpdateInput{NewAssigneeUserID: &w.omar.UserID})
	if err != nil {
		t.Fatalf("reassigning between people on a non-role scope: %v", err)
	}
	if got.AssigneeUserID == nil || *got.AssigneeUserID != w.omar.UserID {
		t.Errorf("assignee = %v, want Omar", got.AssigneeUserID)
	}
	// An agent on such a task is still refused, with the scope as the reason.
	a := w.agent("Copywriter")
	if _, err := task.Service().Update(w.ctx, w.admin, tk.ID, task.UpdateInput{NewAssigneeUserID: &a.UserID}); err == nil {
		t.Error("an agent was given a task that belongs to no role")
	}
}
