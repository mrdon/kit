package task

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/delegations"
	"github.com/mrdon/kit/internal/services"
)

// Only a person grants or revokes, and only for themselves: an agent, a
// device and an admin acting for someone else all fail, on both surfaces'
// shared implementation.
func TestDelegations_OnlyThePersonManagesTheirOwn(t *testing.T) {
	w := newRouteWorld(t)
	ctx := context.Background()
	alice, admin := w.caller(t, w.alice), w.caller(t, w.admin)
	ds := delegations.NewService(w.pool)

	if _, err := ds.Grant(ctx, alice, "Marketing Bot", "mail.read"); err != nil {
		t.Fatalf("Alice granting: %v", err)
	}
	if _, err := ds.Grant(ctx, alice, "marketing bot", "mail.read"); err != nil {
		t.Fatalf("granting again must be a no-op: %v", err)
	}
	if _, err := ds.Grant(ctx, alice, "Marketing Bot", "mail.delete"); !errors.Is(err, delegations.ErrUnknownPermission) {
		t.Errorf("an unknown permission: %v", err)
	}
	if _, err := ds.Grant(ctx, alice, "Nobody", "mail.read"); !errors.Is(err, delegations.ErrNoSuchAgent) {
		t.Errorf("an unknown agent: %v", err)
	}
	// An admin has no way to name Alice: their own call changes their own data only.
	if _, err := ds.Grant(ctx, admin, "Marketing Bot", "mail.send"); err != nil {
		t.Fatalf("the admin delegating their own mail: %v", err)
	}
	if ok, _ := delegations.Has(ctx, w.pool, w.tenant.ID, w.alice.ID, w.mkt.ID, delegations.MailSend); ok {
		t.Error("an admin's grant landed on Alice")
	}
	if _, err := ds.Revoke(ctx, admin, "Marketing Bot", "mail.read"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := delegations.Has(ctx, w.pool, w.tenant.ID, w.alice.ID, w.mkt.ID, delegations.MailRead); !ok {
		t.Error("an admin's revoke took Alice's delegation back")
	}

	agent := *w.run
	device := &services.Caller{Kind: services.CallerDevice, TenantID: w.tenant.ID}
	for who, c := range map[string]*services.Caller{"an agent": &agent, "a device": device, "nobody": nil} {
		for _, tool := range []string{toolListDelegations, toolGrantDelegation, toolRevokeDelegation} {
			text, refused, err := delegationToolText(ctx, w.svc, c, tool, "Marketing Bot", "mail.read")
			if err != nil || !refused || !strings.Contains(text, "only they can") {
				t.Errorf("%s calling %s: %q refused=%v err=%v", who, tool, text, refused, err)
			}
		}
	}
	if ok, _ := delegations.Has(ctx, w.pool, w.tenant.ID, w.alice.ID, w.mkt.ID, delegations.MailRead); !ok {
		t.Error("an agent revoked Alice's delegation")
	}
	text, refused, err := delegationToolText(ctx, w.svc, alice, toolListDelegations, "", "")
	if err != nil || refused || !strings.Contains(text, "Marketing Bot: mail.read") {
		t.Errorf("list = %q %v %v", text, refused, err)
	}
}

// A delegation does nothing while its agent is off or deleted, and counts
// again when it is back on; and it never crosses tenants.
func TestDelegations_InertWhileTheAgentIsOffAndPerTenant(t *testing.T) {
	w := newRouteWorld(t)
	ctx := context.Background()
	ds := delegations.NewService(w.pool)
	alice := w.caller(t, w.alice)
	if _, err := ds.Grant(ctx, alice, "Marketing Bot", "mail.send"); err != nil {
		t.Fatal(err)
	}
	has := func(tenant uuid.UUID) bool {
		ok, err := delegations.Has(ctx, w.pool, tenant, w.alice.ID, w.mkt.ID, delegations.MailSend)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !has(w.tenant.ID) || has(uuid.New()) {
		t.Fatal("a delegation is not visible to its own tenant, or is visible to another")
	}
	for _, off := range []string{"enabled = false", "deleted_at = now()"} {
		if _, err := w.pool.Exec(ctx, `UPDATE agent_profiles SET `+off+` WHERE tenant_id = $1 AND user_id = $2`, w.tenant.ID, w.mkt.ID); err != nil {
			t.Fatal(err)
		}
		if has(w.tenant.ID) {
			t.Errorf("a delegation counted with %s", off)
		}
		list, _ := ds.List(ctx, alice)
		if len(list) != 1 || list[0].Live {
			t.Errorf("the list should show the delegation as inert: %+v", list)
		}
		// She can still take it back.
		if _, err := w.pool.Exec(ctx, `UPDATE agent_profiles SET enabled = true, deleted_at = NULL WHERE tenant_id = $1 AND user_id = $2`, w.tenant.ID, w.mkt.ID); err != nil {
			t.Fatal(err)
		}
	}
	if !has(w.tenant.ID) {
		t.Error("the delegation did not come back with the agent")
	}
	// A second tenant's person cannot see or reach the first's agents.
	other := newFixture(t)
	oc := other.caller(t, other.alice)
	if list, _ := ds.List(ctx, oc); len(list) != 0 {
		t.Errorf("another tenant lists %+v", list)
	}
	if _, err := ds.Grant(ctx, oc, w.mkt.ID.String(), "mail.read"); !errors.Is(err, delegations.ErrNoSuchAgent) {
		t.Errorf("granting to another tenant's agent: %v", err)
	}
}

func (w *routeWorld) delegate(t *testing.T, perm string) {
	t.Helper()
	if _, err := delegations.NewService(w.pool).Grant(context.Background(), w.caller(t, w.alice), "Marketing Bot", perm); err != nil {
		t.Fatalf("delegating %s: %v", perm, err)
	}
}

func subjectOf(t *testing.T, w *routeWorld) *uuid.UUID {
	t.Helper()
	tasks := w.tasksByKeyPrefix(t)
	if len(tasks) != 1 {
		t.Fatalf("%d routed tasks", len(tasks))
	}
	return tasks[0].OnBehalfOf
}

// The routed task carries the person as its subject only when the target
// holds mail.read from them, and it is set from the run, not the input.
func TestRoute_SubjectOnlyWithMailReadDelegation(t *testing.T) {
	w := newRouteWorld(t)
	w.allow(t, "Marketing Bot")
	w.delegate(t, delegations.MailSend) // send alone does not open mail
	if _, err := w.route(downtown("Marketing Bot")); err != nil {
		t.Fatal(err)
	}
	if got := subjectOf(t, w); got != nil {
		t.Fatalf("subject = %v without mail.read", got)
	}
	if role := w.roleOf(t, w.tasksByKeyPrefix(t)[0]); role != "marketing" {
		t.Errorf("without a delegation the task is in role %q, want marketing", role)
	}

	w2 := newRouteWorld(t)
	w2.allow(t, "Marketing Bot")
	w2.delegate(t, delegations.MailRead)
	if _, err := w2.route(downtown("Marketing Bot")); err != nil {
		t.Fatal(err)
	}
	got := subjectOf(t, w2)
	if got == nil || *got != w2.alice.ID {
		t.Fatalf("subject = %v, want Alice", got)
	}
	tk := w2.tasksByKeyPrefix(t)[0]
	if tk.AssigneeUserID == nil || *tk.AssigneeUserID != w2.mkt.ID {
		t.Errorf("assignee = %v, want the Marketing agent", tk.AssigneeUserID)
	}
	// A task that carries Alice's mail is hers alone (a personal task), not the team's.
	if role := w2.roleOf(t, tk); role != "" {
		t.Errorf("the delegated task is in role %q, want a personal scope", role)
	}
	var owner *uuid.UUID
	if err := w2.pool.QueryRow(context.Background(), `SELECT user_id FROM scopes WHERE tenant_id = $1 AND id = $2`, w2.tenant.ID, tk.ScopeID).Scan(&owner); err != nil || owner == nil || *owner != w2.alice.ID {
		t.Errorf("the delegated task's scope belongs to %v (%v), want Alice", owner, err)
	}
}

func (w *routeWorld) roleOf(t *testing.T, tk Task) string {
	t.Helper()
	var name string
	if err := w.pool.QueryRow(context.Background(), `
		SELECT COALESCE(r.name, '') FROM scopes s LEFT JOIN roles r ON r.id = s.role_id AND r.tenant_id = s.tenant_id
		WHERE s.tenant_id = $1 AND s.id = $2`, w.tenant.ID, tk.ScopeID).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

// putBatchMail makes message uid part of the batch in flight for Alice's mailbox.
func (w *routeWorld) putBatchMail(t *testing.T, uid int, messageID, from, subject string) {
	t.Helper()
	ctx := context.Background()
	batch := uuid.New()
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO app_task_triage_mailboxes (tenant_id, binding_id, user_id, uid_validity, last_uid, pending_batch_id, pending_count)
		VALUES ($1, $2, $3, 7, 0, $4, 1)
		ON CONFLICT (tenant_id, binding_id, user_id) DO UPDATE SET pending_batch_id = $4`,
		w.tenant.ID, uuid.Nil, w.alice.ID, batch); err != nil {
		t.Fatal(err)
	}
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO app_task_triage_mail (tenant_id, binding_id, user_id, uid_validity, uid, message_id, from_addr, subject, agent_user_id, batch_id)
		VALUES ($1, $2, $3, 7, $4, $5, $6, $7, $8, $9)`,
		w.tenant.ID, uuid.Nil, w.alice.ID, uid, messageID, from, subject, w.triage.ID, batch); err != nil {
		t.Fatal(err)
	}
}

// source_uid is looked up in the run's batch by code; a uid from anywhere
// else is refused, and what is stored is cleaned.
func TestRoute_SourceUIDStoresTheReplyDetails(t *testing.T) {
	w := newRouteWorld(t)
	w.allow(t, "Marketing Bot")
	w.putBatchMail(t, 41, "<dana-1@dd.test>", "Dana\u202e <dana@dd.test>", "Sponsor\nship  panel")

	in := downtown("Marketing Bot")
	in.SourceUID = 99
	text, refused, err := routeToolText(w.route(in))
	if err != nil || !refused || !strings.Contains(text, "not in this run's batch") {
		t.Fatalf("a uid outside the batch: %q refused=%v err=%v", text, refused, err)
	}
	if n := len(w.tasksByKeyPrefix(t)); n != 0 {
		t.Fatalf("%d tasks made for a refused uid", n)
	}

	in.SourceUID = 41
	if _, err := w.route(in); err != nil {
		t.Fatal(err)
	}
	tk := w.tasksByKeyPrefix(t)[0]
	if tk.ReplyMessageID != "<dana-1@dd.test>" || tk.ReplyFrom != "Dana <dana@dd.test>" || tk.ReplySubject != "Sponsor ship panel" {
		t.Errorf("reply details = %q %q %q", tk.ReplyMessageID, tk.ReplyFrom, tk.ReplySubject)
	}
	if strings.Contains(tk.Description, "dana-1@dd.test") {
		t.Error("the stored Message-ID leaked into the task text")
	}
}
