package agents

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// runCaller is the caller an agent's run has on a task, built the way the
// run path builds it.
func (w *world) runCaller(agentID, taskID uuid.UUID) *services.Caller {
	c := w.callerFor(agentID)
	c.RunTaskID = &taskID
	return c
}

func (w *world) requesterOK(c *services.Caller) bool {
	w.t.Helper()
	err := w.svc.checkRequesterAdmin(w.ctx, c)
	if err != nil && !errors.Is(err, services.ErrAgentRequesterNotAdmin) {
		w.t.Fatalf("unexpected error: %v", err)
	}
	return err == nil
}

func (w *world) taskBy(c *services.Caller, title string, agentID uuid.UUID) *task.Task {
	w.t.Helper()
	tk, err := task.Service().Create(w.ctx, c, task.CreateInput{Title: title, RoleName: roleMarketing, AssigneeUserID: &agentID})
	if err != nil {
		w.t.Fatalf("creating task: %v", err)
	}
	return tk
}

func (w *world) binding(createdBy *uuid.UUID, agentID uuid.UUID) uuid.UUID {
	w.t.Helper()
	id := uuid.New()
	if _, err := w.pool.Exec(w.ctx, `INSERT INTO trigger_bindings (tenant_id, id, kind, agent_user_id, role_id, created_by)
		VALUES ($1, $2, 'test', $3, $4, $5)`, w.tenant.ID, id, agentID, w.roleID(roleMarketing), createdBy); err != nil {
		w.t.Fatalf("inserting binding: %v", err)
	}
	return id
}

func (w *world) openBy(binding uuid.UUID, agentID uuid.UUID, subject *uuid.UUID) *task.Task {
	w.t.Helper()
	res, err := task.Service().OpenForAgent(w.ctx, task.AgentTask{
		TenantID: w.tenant.ID, App: "test", AgentUserID: agentID, RoleName: roleMarketing,
		Title: "opened", DedupKey: "test:" + uuid.NewString(), BindingID: &binding, Subject: subject,
	})
	if err != nil || res.Task == nil {
		w.t.Fatalf("opening task: %v (skipped %q)", err, res.Skipped)
	}
	return res.Task
}

func TestRequester_AdminAssignedAllowedNonAdminRefused(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Analyst")
	b := w.agent("Second")

	byAdmin := w.taskBy(w.admin, "by admin", a.UserID)
	if !w.requesterOK(w.runCaller(a.UserID, byAdmin.ID)) {
		t.Error("a task an admin gave the agent was refused")
	}
	byMaya := w.taskBy(w.maya, "by maya", a.UserID)
	if w.requesterOK(w.runCaller(a.UserID, byMaya.ID)) {
		t.Error("a task a non-admin gave the agent was allowed")
	}
	// Created by an admin, handed to another agent by a non-admin: the last
	// assigner is who asked.
	moved := w.taskBy(w.admin, "moved", a.UserID)
	if _, err := task.Service().Update(w.ctx, w.maya, moved.ID, task.UpdateInput{NewAssigneeUserID: &b.UserID}); err != nil {
		t.Fatalf("reassigning: %v", err)
	}
	if w.requesterOK(w.runCaller(b.UserID, moved.ID)) {
		t.Error("a task reassigned by a non-admin was allowed")
	}
	// And the other way: an admin reassigning makes it theirs again.
	if _, err := task.Service().Update(w.ctx, w.admin, moved.ID, task.UpdateInput{NewAssigneeUserID: &a.UserID}); err != nil {
		t.Fatalf("reassigning back: %v", err)
	}
	if !w.requesterOK(w.runCaller(a.UserID, moved.ID)) {
		t.Error("a task an admin reassigned was refused")
	}
}

func TestRequester_TriggerTasksUseTheBindingCreator(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Analyst")
	good := w.openBy(w.binding(&w.admin.UserID, a.UserID), a.UserID, nil)
	if !w.requesterOK(w.runCaller(a.UserID, good.ID)) {
		t.Error("a task from an admin's binding was refused")
	}
	bad := w.openBy(w.binding(&w.maya.UserID, a.UserID), a.UserID, nil)
	if w.requesterOK(w.runCaller(a.UserID, bad.ID)) {
		t.Error("a task from a non-admin's binding was allowed")
	}
	orphan := w.openBy(w.binding(nil, a.UserID), a.UserID, nil)
	if w.requesterOK(w.runCaller(a.UserID, orphan.ID)) {
		t.Error("a task from a binding with no creator was allowed")
	}
	// A non-admin reassigning a trigger task takes it over.
	if _, err := task.Service().Update(w.ctx, w.maya, good.ID, task.UpdateInput{NewAssigneeUserID: &a.UserID}); err != nil {
		t.Fatalf("assign: %v", err)
	}
}

func TestRequester_SubjectRunsAndNoTaskRefused(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Analyst")
	subject := w.person("Sam", roleMarketing)
	about := w.openBy(w.binding(&w.admin.UserID, a.UserID), a.UserID, &subject.UserID)
	if w.requesterOK(w.runCaller(a.UserID, about.ID)) {
		t.Error("a run about one person was allowed")
	}
	plain := w.openBy(w.binding(&w.admin.UserID, a.UserID), a.UserID, nil)
	c := w.runCaller(a.UserID, plain.ID)
	c.SubjectUserID = &subject.UserID
	if w.requesterOK(c) {
		t.Error("a caller with a subject was allowed")
	}
	if w.requesterOK(w.callerFor(a.UserID)) {
		t.Error("a run with no task was allowed")
	}
}

func TestRequester_ADemotedAdminNoLongerCounts(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Analyst")
	boss := w.person("Boss", models.RoleAdmin)
	byBoss := w.taskBy(boss, "by boss", a.UserID)
	viaBinding := w.openBy(w.binding(&boss.UserID, a.UserID), a.UserID, nil)
	for _, tk := range []*task.Task{byBoss, viaBinding} {
		if !w.requesterOK(w.runCaller(a.UserID, tk.ID)) {
			t.Fatalf("task %s refused while its requester is an admin", tk.Title)
		}
	}
	if err := models.UnassignRole(w.ctx, w.pool, w.tenant.ID, boss.UserID, models.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	for _, tk := range []*task.Task{byBoss, viaBinding} {
		if w.requesterOK(w.runCaller(a.UserID, tk.ID)) {
			t.Errorf("task %s allowed after its requester lost admin", tk.Title)
		}
	}
}

func TestRequester_OnlyAgentsAreChecked_AndGrantWarns(t *testing.T) {
	if err := services.CheckAgentByGrant(t.Context(), &services.Caller{IsAdmin: true}); err != nil {
		t.Errorf("a person was checked: %v", err)
	}
	old := services.AgentRequesterCheck
	services.AgentRequesterCheck = nil
	defer func() { services.AgentRequesterCheck = old }()
	if err := services.CheckAgentByGrant(t.Context(), &services.Caller{AgentUser: true}); err == nil {
		t.Error("an agent passed with no check installed")
	}
}
