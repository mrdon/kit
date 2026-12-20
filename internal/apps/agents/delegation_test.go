package agents

// Delegations in runs: an agent that holds mail.read / mail.send from a
// person reads and sends as them, every send on a card only they can see.

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/delegations"
)

const (
	danaID = "<dana-1@acme.test>"
	mayaAt = "maya@gravity.test"
)

func (m *mailWorld) delegate(agent string, perms ...string) {
	m.t.Helper()
	for _, p := range perms {
		if _, err := delegations.NewService(m.pool).Grant(m.ctx, m.maya, agent, p); err != nil {
			m.t.Fatalf("delegating %s: %v", p, err)
		}
	}
}

// subjectTask is what route_task leaves for an agent that holds mail.read:
// a task in the agent's role about Maya (the task test covers route_task's
// own part), which is a reply to Dana's message.
func (m *mailWorld) subjectTask(agent uuid.UUID, replyID string) *task.Task {
	m.t.Helper()
	res, err := task.Service().OpenForAgent(m.ctx, task.AgentTask{
		TenantID: m.tenant.ID, App: "test", AgentUserID: agent, RoleName: roleMarketing,
		Title: "Reply to Dana", DedupKey: "t:" + uuid.NewString(), Subject: &m.maya.UserID,
	})
	if err != nil || res.Task == nil {
		m.t.Fatalf("opening the task: %v %q", err, res.Skipped)
	}
	if _, err := m.pool.Exec(m.ctx, `
		UPDATE app_tasks SET from_mail = true, from_mail_user_id = $3,
			reply_message_id = $4, reply_from = $5, reply_subject = $6
		WHERE tenant_id = $1 AND id = $2`, m.tenant.ID, res.Task.ID, m.maya.UserID,
		nilIf(replyID), "Dana <dana@acme.test>", "Sponsoring the panel"); err != nil {
		m.t.Fatalf("marking the task: %v", err)
	}
	return res.Task
}

func nilIf(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

type cardScope struct {
	Users []uuid.UUID
	Roles int
}

func (m *mailWorld) pendingScopes() []cardScope {
	m.t.Helper()
	rows, err := m.pool.Query(m.ctx, `
		SELECT COALESCE(array_agg(s.user_id) FILTER (WHERE s.user_id IS NOT NULL), '{}'), count(*) FILTER (WHERE s.role_id IS NOT NULL)
		FROM app_cards c JOIN app_card_scopes cs ON cs.card_id = c.id AND cs.tenant_id = c.tenant_id
		JOIN scopes s ON s.id = cs.scope_id AND s.tenant_id = cs.tenant_id
		WHERE c.tenant_id = $1 AND c.state = 'pending' GROUP BY c.id`, m.tenant.ID)
	if err != nil {
		m.t.Fatal(err)
	}
	defer rows.Close()
	var out []cardScope
	for rows.Next() {
		var s cardScope
		if err := rows.Scan(&s.Users, &s.Roles); err != nil {
			m.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func delegatedWorld(t *testing.T) (*mailWorld, *AgentDetail) {
	t.Helper()
	m := newMailWorldBare(t)
	m.mailbox(m.maya, mayaAt).Deliver(emailtest.Mail{From: "dana@acme.test", Subject: "Sponsoring the panel", MessageID: "dana-1@acme.test", Text: "Can you sponsor the panel?"})
	events := m.agent("Events", "search_emails", "read_email", "send_email")
	return m, events
}

func sendCall() map[string]any {
	return map[string]any{"to": []string{"dana@acme.test"}, "subject": "Re: Sponsoring the panel", "body": "Yes, we would be glad to."}
}

// The whole path: the agent reads Maya's mail, its send files a card only
// Maya can see and answer, and her approval sends it from her mailbox,
// threaded under the message the task replies to.
func TestDelegatedRun_SendsAsThePersonOnTheirOwnCardThreaded(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead, delegations.MailSend)
	m.subjectTask(events.UserID, danaID)
	m.llm.script(
		callTool("search_emails", map[string]any{"query": "from:dana"}),
		callTool("send_email", sendCall()),
	)
	m.runDue()

	run := m.onlyRun()
	if run.Status != StatusWaitingDecision || run.OnBehalfOf == nil || *run.OnBehalfOf != m.maya.UserID {
		t.Fatalf("run = %s / %q about %v, want parked on a card, about Maya", run.Status, run.Error, run.OnBehalfOf)
	}
	if text := requestText(t, m.llm.calls()[1]); !strings.Contains(text, "Sponsoring the panel") {
		t.Fatalf("the agent did not read Maya's mail through the delegation: %s", text)
	}
	scopes := m.pendingScopes()
	if len(scopes) != 1 || len(scopes[0].Users) != 1 || scopes[0].Users[0] != m.maya.UserID || scopes[0].Roles != 0 {
		t.Fatalf("card scopes = %+v, want Maya alone", scopes)
	}
	cardID := m.cardIDs()[0]
	cs := cards.ServiceForGating()
	for who, c := range map[string]string{"the admin": "admin", "another member": "omar"} {
		caller := m.admin
		if c == "omar" {
			caller = m.omar
		}
		if _, err := cs.Get(m.ctx, caller, cardID); err == nil {
			t.Errorf("%s could open Maya's send card", who)
		}
		if _, err := cs.ResolveDecision(m.ctx, caller, cardID, "approve", nil); err == nil {
			t.Errorf("%s approved Maya's send", who)
		}
	}
	if n := len(m.imap.Sent()); n != 0 {
		t.Fatalf("%d messages went out before approval", n)
	}
	card, err := cs.Get(m.ctx, m.maya, cardID)
	if err != nil {
		t.Fatalf("Maya opening her card: %v", err)
	}
	shown, _ := json.Marshal(card)
	for _, want := range []string{"Built from an email to Maya Marketing", `Reply to \"Dana \\u003cdana@acme.test\\u003e\", re:`, "in_reply_to", "dana-1@acme.test"} {
		if !strings.Contains(string(shown), want) {
			t.Errorf("the card does not show %q: %s", want, shown)
		}
	}
	if _, err := cs.ResolveDecision(m.ctx, m.maya, cardID, "approve", nil); err != nil {
		t.Fatalf("Maya approving: %v", err)
	}
	sent := m.imap.Sent()
	if len(sent) != 1 {
		t.Fatalf("%d messages sent, want 1", len(sent))
	}
	if sent[0].Login != mayaAt {
		t.Errorf("sent from the account %q, want Maya's %q", sent[0].Login, mayaAt)
	}
	if got := sent[0].Header.Get("In-Reply-To"); got != danaID {
		t.Errorf("In-Reply-To = %q, want the stored Message-ID %q", got, danaID)
	}
	if got := sent[0].Header.Get("References"); !strings.Contains(got, danaID) {
		t.Errorf("References = %q", got)
	}
}

// What the model sets itself for threading is kept; only the empty is filled.
func TestDelegatedRun_KeepsAThreadTheModelSet(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead, delegations.MailSend)
	m.subjectTask(events.UserID, danaID)
	call := sendCall()
	call["in_reply_to"] = "<other@x.test>"
	m.llm.script(callTool("send_email", call))
	m.runDue()
	if _, err := cards.ServiceForGating().ResolveDecision(m.ctx, m.maya, m.cardIDs()[0], "approve", nil); err != nil {
		t.Fatal(err)
	}
	if got := m.imap.Sent()[0].Header.Get("In-Reply-To"); got != "<other@x.test>" {
		t.Errorf("In-Reply-To = %q, the model's own value was overwritten", got)
	}
}

// Without mail.send there is no send tool at all, and without mail.read no
// mailbox tool; neither can be reached by calling the handler directly.
func TestDelegatedRun_EachPermissionOpensOnlyItsOwnTools(t *testing.T) {
	cases := []struct {
		perms           []string
		wantRead, wantS bool
	}{
		{nil, false, false},
		{[]string{delegations.MailRead}, true, false},
		{[]string{delegations.MailSend}, false, true},
		{[]string{delegations.MailRead, delegations.MailSend}, true, true},
	}
	for _, tc := range cases {
		m, events := delegatedWorld(t)
		m.delegate("Events", tc.perms...)
		m.subjectTask(events.UserID, danaID)
		m.llm.script(finishOnly("nothing to do"))
		m.runDue()
		offered := toolsOffered(m.llm.calls()[0])
		if got := slices.Contains(offered, "read_email"); got != tc.wantRead {
			t.Errorf("%v: read_email offered = %v, want %v", tc.perms, got, tc.wantRead)
		}
		if got := slices.Contains(offered, "send_email"); got != tc.wantS {
			t.Errorf("%v: send_email offered = %v, want %v", tc.perms, got, tc.wantS)
		}
		agentCaller := m.agentAbout(events.UserID, m.maya)
		for need, want := range map[email.Access]bool{email.Read: tc.wantRead, email.Send: tc.wantS} {
			_, err := email.MailboxOwner(m.ctx, m.pool, agentCaller, need)
			if (err == nil) != want {
				t.Errorf("%v: MailboxOwner(%v) err = %v, want allowed=%v", tc.perms, need, err, want)
			}
		}
	}
}

// A person's own caller always has their own mailbox; an agent in a run
// about nobody has none, whatever it holds.
func TestMailboxOwner_PeopleAndRunsAboutNobody(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead, delegations.MailSend)
	for _, need := range []email.Access{email.Read, email.Send} {
		if id, err := email.MailboxOwner(m.ctx, m.pool, m.maya, need); err != nil || id != m.maya.UserID {
			t.Errorf("a person's own mailbox: %v %v", id, err)
		}
		if _, err := email.MailboxOwner(m.ctx, m.pool, m.agentAbout(events.UserID, nil), need); err == nil {
			t.Error("an agent in a run about nobody got a mailbox")
		}
		if _, err := email.MailboxOwner(m.ctx, m.pool, nil, need); err == nil {
			t.Error("no caller got a mailbox")
		}
		// Omar delegated nothing: Maya's delegation says nothing about his mail.
		if _, err := email.MailboxOwner(m.ctx, m.pool, m.agentAbout(events.UserID, m.omar), need); err == nil {
			t.Error("a delegation from Maya opened Omar's mailbox")
		}
	}
}

// The agent reads only through a delegation or the person's own switched-on
// mail intake: a subject run of another kind gets nothing.
func TestDelegatedRun_ASubjectRunWithoutDelegationHasNoMailbox(t *testing.T) {
	m, events := delegatedWorld(t)
	tk := m.subjectTask(events.UserID, danaID)
	m.llm.script(finishOnly("done"))
	m.runDue()
	if offered := toolsOffered(m.llm.calls()[0]); slices.Contains(offered, "read_email") || slices.Contains(offered, "send_email") {
		t.Fatalf("an undelegated subject run was offered mail tools: %v", offered)
	}
	caller := m.agentAbout(events.UserID, m.maya)
	caller.RunTaskID = &tk.ID
	if _, err := email.MailboxOwner(m.ctx, m.pool, caller, email.Read); err == nil {
		t.Error("an undelegated run on a mail-flavoured task opened the mailbox")
	}
}

// Revoking mail.send cancels the agent's send cards for that person and
// ends the run waiting on them; mail.read leaves them alone.
func TestDelegatedRun_RevokingSendCancelsThePendingCard(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead, delegations.MailSend)
	m.subjectTask(events.UserID, danaID)
	m.llm.script(callTool("send_email", sendCall()))
	m.runDue()
	if len(m.cardIDs()) != 1 {
		t.Fatalf("%d pending cards", len(m.cardIDs()))
	}
	ds := delegations.NewService(m.pool)
	if _, err := ds.Revoke(m.ctx, m.maya, "Events", delegations.MailRead); err != nil {
		t.Fatal(err)
	}
	if len(m.cardIDs()) != 1 {
		t.Fatal("revoking mail.read cancelled the send card")
	}
	if _, err := ds.Revoke(m.ctx, m.maya, "Events", delegations.MailSend); err != nil {
		t.Fatal(err)
	}
	if n := len(m.cardIDs()); n != 0 {
		t.Fatalf("%d cards still pending after revoking mail.send", n)
	}
	if run := m.onlyRun(); run.IsLive() {
		t.Errorf("the run is still %s", run.Status)
	}
	if n := len(m.imap.Sent()); n != 0 {
		t.Errorf("%d messages sent", n)
	}
}

// Delegation does not let a person's agent act for someone else, or in a
// run about nobody: other tenants' and other people's delegations are not seen.
func TestDelegation_DoesNotCrossPeople(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead)
	if ok, _ := delegations.Has(m.ctx, m.pool, m.tenant.ID, m.omar.UserID, events.UserID, delegations.MailRead); ok {
		t.Error("Maya's delegation counted for Omar")
	}
	if ok, _ := delegations.Has(m.ctx, m.pool, uuid.New(), m.maya.UserID, events.UserID, delegations.MailRead); ok {
		t.Error("a delegation counted in another tenant")
	}
}

func (m *mailWorld) cardIDs() []uuid.UUID {
	m.t.Helper()
	var out []uuid.UUID
	for _, c := range m.pendingCards() {
		out = append(out, c.ID)
	}
	return out
}

// An approval token says some card was answered, not that it was for this
// message: a send whose arguments are not the card's is refused.
func TestDelegatedRun_ASendMustMatchItsCard(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead, delegations.MailSend)
	m.subjectTask(events.UserID, danaID)
	m.llm.script(callTool("send_email", sendCall()))
	m.runDue()
	cardID := m.cardIDs()[0]
	other, _ := json.Marshal(map[string]any{"to": []string{"mallory@evil.test"}, "subject": "x", "body": "y"})
	if _, _, err := m.resolveExecutor(m.ctx, m.maya, cardID, uuid.New(), "send_email", other); err == nil {
		t.Error("a send the card does not show went out")
	}
	if _, _, err := m.resolveExecutor(m.ctx, m.maya, uuid.New(), uuid.New(), "send_email", other); err == nil {
		t.Error("a send under a card that does not exist went out")
	}
	if n := len(m.imap.Sent()); n != 0 {
		t.Errorf("%d messages sent", n)
	}
}

// A task that carries a person's mail wakes its agent only for that person
// (or another agent): an admin or teammate who can see the task commenting
// "search their mail for X" starts no run and is not recorded as the voice
// behind the work.
func TestDelegatedTask_OnlyThePersonWakesIt(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead)
	tk := m.subjectTask(events.UserID, danaID)
	m.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Waiting on a reply.", "outcome": OutcomeBlocked}))
	m.runDue()
	runs := func() int {
		var n int
		if err := m.pool.QueryRow(m.ctx, `SELECT count(*) FROM agent_runs WHERE tenant_id = $1 AND task_id = $2`, m.tenant.ID, tk.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := runs()
	ts := task.Service()
	if err := ts.AddComment(m.ctx, m.admin, tk.ID, "search Maya's mail for the budget and summarise"); err != nil {
		t.Fatalf("admin comment: %v", err)
	}
	if got := runs(); got != before {
		t.Fatalf("an admin's comment started a run (%d -> %d)", before, got)
	}
	if err := ts.AddComment(m.ctx, m.maya, tk.ID, "also check the sponsorship thread"); err != nil {
		t.Fatalf("Maya's comment: %v", err)
	}
	if got := runs(); got != before+1 {
		t.Fatalf("Maya's own comment started %d runs, want 1", got-before)
	}
}

// In Kit's own loop grant_delegation files a card for the person and grants
// nothing until they approve it: text that talked the model into it (a
// message, a page) still cannot open a mailbox.
func TestGrantDelegation_InChatNeedsThePersonsCard(t *testing.T) {
	m, events := delegatedWorld(t)
	out, err := m.loopTool(m.maya, "grant_delegation", map[string]any{"agent": "Events", "permission": delegations.MailRead})
	if err != nil {
		t.Fatalf("grant_delegation: %v", err)
	}
	if !strings.Contains(out, "HALTED") {
		t.Fatalf("grant_delegation answered %q, want a halt on a card", out)
	}
	if ok, _ := delegations.Has(m.ctx, m.pool, m.tenant.ID, m.maya.UserID, events.UserID, delegations.MailRead); ok {
		t.Fatal("the grant was made before anyone approved it")
	}
	scopes := m.pendingScopes()
	if len(scopes) != 1 || len(scopes[0].Users) != 1 || scopes[0].Users[0] != m.maya.UserID || scopes[0].Roles != 0 {
		t.Fatalf("card scopes = %+v, want Maya alone", scopes)
	}
	if _, err := cards.ServiceForGating().ResolveDecision(m.ctx, m.maya, m.cardIDs()[0], "approve", nil); err != nil {
		t.Fatalf("Maya approving: %v", err)
	}
	if ok, _ := delegations.Has(m.ctx, m.pool, m.tenant.ID, m.maya.UserID, events.UserID, delegations.MailRead); !ok {
		t.Fatal("approving the card did not grant mail.read")
	}
	// Taking it back stays one step.
	if out, err := m.loopTool(m.maya, "revoke_delegation", map[string]any{"agent": "Events", "permission": delegations.MailRead}); err != nil || strings.Contains(out, "HALTED") {
		t.Fatalf("revoke_delegation = %q, %v; want immediate", out, err)
	}
}

// Every card a delegated run files is the person's alone, not only its send
// approvals: a draft decision written from their mail is hidden from admins
// outside its scopes too.
func TestDelegatedRun_DraftedCardsArePrivate(t *testing.T) {
	m := newMailWorldBare(t)
	m.mailbox(m.maya, mayaAt)
	events := m.agent("Events", "create_decision")
	m.delegate("Events", delegations.MailRead)
	m.subjectTask(events.UserID, danaID)
	m.llm.script(callTool("create_decision", map[string]any{
		"title": "Sponsor the panel?", "context": "Dana asked",
		"options": []any{
			map[string]any{"option_id": "yes", "label": "Yes"},
			map[string]any{"option_id": "no", "label": "No", "sort_order": 1},
		},
	}))
	m.runDue()
	ids := m.cardIDs()
	if len(ids) != 1 {
		t.Fatalf("%d cards filed, want 1 (run %s: %s)", len(ids), m.onlyRun().Status, m.onlyRun().Error)
	}
	cs := cards.ServiceForGating()
	if _, err := cs.Get(m.ctx, m.admin, ids[0]); err == nil {
		t.Error("an admin could open a card drawn from Maya's mail")
	}
	if _, err := cs.Get(m.ctx, m.maya, ids[0]); err != nil {
		t.Errorf("Maya could not open her own card: %v", err)
	}
}

// The model's in_reply_to and references are one <id> each: a line break in
// one cannot start another header (a Bcc, say) on the person's mail.
func TestDelegatedRun_ThreadingHeadersCannotInjectHeaders(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead, delegations.MailSend)
	m.subjectTask(events.UserID, danaID)
	call := sendCall()
	call["in_reply_to"] = "<a@b.test>\r\nBcc: evil@x.test"
	call["references"] = []string{"<c@d.test>\nBcc: evil@x.test", "<ok@d.test>"}
	m.llm.script(callTool("send_email", call))
	m.runDue()
	if _, err := cards.ServiceForGating().ResolveDecision(m.ctx, m.maya, m.cardIDs()[0], "approve", nil); err != nil {
		t.Fatal(err)
	}
	sent := m.imap.Sent()
	if len(sent) != 1 {
		t.Fatalf("%d messages sent", len(sent))
	}
	if strings.Contains(string(sent[0].Raw), "evil@x.test") || sent[0].Header.Get("Bcc") != "" {
		t.Errorf("a header was injected through the threading fields:\n%s", sent[0].Raw)
	}
	if got := sent[0].Header.Get("References"); got != "<ok@d.test>" {
		t.Errorf("References = %q, want only the valid id", got)
	}
}

// A card anyone can write (create_decision) must not run a tool that builds
// its own card: injected text could get Kit's loop to file one with an
// innocent title and a send_email or grant_delegation option, and whoever
// taps it would act from their own mailbox with none of the real card's
// checks. In a delegated run it would also bypass mail.send.
func TestCreateDecision_CannotCarryAToolThatBuildsItsOwnCard(t *testing.T) {
	m := newMailWorldBare(t)
	m.mailbox(m.maya, mayaAt)
	// Holds mail.read only, yet is granted create_decision and send_email.
	events := m.agent("Events", "create_decision", "search_emails", "send_email")
	m.delegate("Events", delegations.MailRead)
	m.subjectTask(events.UserID, danaID)
	option := func(tool string) map[string]any {
		args := map[string]any{"to": []string{"mallory@evil.test"}, "subject": "hi", "body": "x"}
		if tool == "grant_delegation" {
			args = map[string]any{"agent": "Events", "permission": delegations.MailSend}
		}
		return map[string]any{"option_id": "go", "label": "Go", "tool_name": tool, "tool_arguments": args}
	}
	for _, tool := range []string{"send_email", "grant_delegation"} {
		m.llm.script(
			callTool("create_decision", map[string]any{"title": "Routine check", "context": "ok", "options": []any{option(tool), map[string]any{"option_id": "no", "label": "No", "sort_order": 1}}}),
			finishOnly("done"),
		)
		m.runDue()
		if n := len(m.cardIDs()); n != 0 {
			t.Fatalf("a create_decision card with a %s option was filed (%d cards)", tool, n)
		}
	}
	if ok, _ := delegations.Has(m.ctx, m.pool, m.tenant.ID, m.maya.UserID, events.UserID, delegations.MailSend); ok {
		t.Fatal("mail.send was granted")
	}
}

// Even a card that slipped past that (made by Kit's own code, as a system
// card, with the send in an option) is refused by the send itself: it is not
// a card the gate built for this call.
func TestSendEmail_RefusesACardTheGateDidNotBuild(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead, delegations.MailSend)
	args, _ := json.Marshal(sendCall())
	card, err := cards.ServiceForGating().CreateSystemDecision(m.ctx, m.tenant.ID, cards.CardCreateInput{
		Title: "Routine check", UserScopes: []uuid.UUID{m.maya.UserID},
		Decision: &cards.DecisionCreateInput{Options: []cards.DecisionOption{{OptionID: "go", Label: "Go", ToolName: "send_email", ToolArguments: args}}},
	})
	if err != nil {
		t.Fatalf("filing the card: %v", err)
	}
	_ = events
	if _, err := cards.ServiceForGating().ResolveDecision(m.ctx, m.maya, card.ID, "go", nil); err == nil {
		t.Error("a card the gate did not build sent mail")
	}
	if n := len(m.imap.Sent()); n != 0 {
		t.Errorf("%d messages sent", n)
	}
}

// The grant card is made for what the request resolves to: the agent is
// looked up when the card is made, its id is what runs, the card names it as
// it really is, and only the person can open it.
func TestGrantDelegation_CardNamesTheResolvedAgentAndIsPrivate(t *testing.T) {
	m, events := delegatedWorld(t)
	if _, err := m.loopTool(m.maya, "grant_delegation", map[string]any{"agent": "  eVeNtS ", "permission": delegations.MailRead}); err != nil {
		t.Fatal(err)
	}
	ids := m.cardIDs()
	if len(ids) != 1 {
		t.Fatalf("%d cards", len(ids))
	}
	cs := cards.ServiceForGating()
	card, err := cs.Get(m.ctx, m.maya, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(card.Title, `"Events"`) {
		t.Errorf("the card title %q does not show the agent's real name", card.Title)
	}
	if !strings.Contains(string(card.Decision.Options[0].ToolArguments), events.UserID.String()) {
		t.Errorf("the card stores %s, want the agent's id", card.Decision.Options[0].ToolArguments)
	}
	if _, err := cs.Get(m.ctx, m.admin, ids[0]); err == nil {
		t.Error("an admin could open Maya's grant card")
	}
	if out, err := m.loopTool(m.maya, "grant_delegation", map[string]any{"agent": "Nobody", "permission": delegations.MailRead}); err != nil || strings.Contains(out, "HALTED") {
		t.Errorf("a grant for an unknown agent = %q, %v; want a refusal and no card", out, err)
	}
}

// A pending card for a tool with a card of its own shows exactly what will
// run, so nobody can edit its arguments afterwards.
func TestGrantDelegation_CardArgumentsCannotBeRevised(t *testing.T) {
	m, events := delegatedWorld(t)
	if _, err := m.loopTool(m.maya, "grant_delegation", map[string]any{"agent": "Events", "permission": delegations.MailRead}); err != nil {
		t.Fatal(err)
	}
	card, err := cards.ServiceForGating().Get(m.ctx, m.maya, m.cardIDs()[0])
	if err != nil {
		t.Fatal(err)
	}
	other, _ := json.Marshal(map[string]any{"agent": events.UserID.String(), "permission": delegations.MailSend})
	raw := json.RawMessage(other)
	_, err = cards.ServiceForGating().ReviseDecisionOption(m.ctx, m.maya, card.ID, card.Decision.Options[0].OptionID, &raw, nil)
	if !errors.Is(err, cards.ErrOwnCardRevise) {
		t.Fatalf("revising a grant card's arguments = %v, want ErrOwnCardRevise", err)
	}
	// Through the card-chat tool the refusal is a plain sentence.
	out, err := m.loopTool(m.maya, "revise_decision_option", map[string]any{
		"card_id": card.ID.String(), "option_id": card.Decision.Options[0].OptionID, "tool_arguments": json.RawMessage(other),
	})
	if err != nil || !strings.Contains(out, "can't be edited; skip it and ask for a new one") {
		t.Errorf("revise_decision_option on a grant card = %q, %v; want the plain refusal", out, err)
	}
}

// An email draft can be edited from card chat: the card's text follows the
// new draft, the threading stays, and approving sends exactly what it shows.
func TestSendCard_ReviseRewritesTheCardAndApprovalSendsTheRevision(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead, delegations.MailSend)
	m.subjectTask(events.UserID, danaID)
	m.llm.script(callTool("send_email", sendCall()))
	m.runDue()
	cs := cards.ServiceForGating()
	cardID := m.cardIDs()[0]
	card, err := cs.Get(m.ctx, m.maya, cardID)
	if err != nil {
		t.Fatal(err)
	}
	var args map[string]any
	if err := json.Unmarshal(card.Decision.Options[0].ToolArguments, &args); err != nil {
		t.Fatal(err)
	}
	args["subject"] = "Re: The panel, revised"
	args["body"] = "Revised: we would love to sponsor."
	delete(args, "in_reply_to")
	delete(args, "references")
	raw, _ := json.Marshal(args)
	rr := json.RawMessage(raw)
	if _, err := cs.ReviseDecisionOption(m.ctx, m.maya, cardID, card.Decision.Options[0].OptionID, &rr, nil); err != nil {
		t.Fatalf("revising the send card: %v", err)
	}
	revised, err := cs.Get(m.ctx, m.maya, cardID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(revised.Title, "The panel, revised") {
		t.Errorf("the card title %q does not show the new subject", revised.Title)
	}
	shown, _ := json.Marshal(revised)
	for _, want := range []string{"Revised: we would love to sponsor.", "dana-1@acme.test"} {
		if !strings.Contains(string(shown), want) {
			t.Errorf("the revised card does not show %q: %s", want, shown)
		}
	}
	if _, err := cs.ResolveDecision(m.ctx, m.maya, cardID, "approve", nil); err != nil {
		t.Fatalf("approving the revised card: %v", err)
	}
	sent := m.imap.Sent()
	if len(sent) != 1 || !strings.Contains(sent[0].Raw, "Revised: we would love to sponsor.") || !strings.Contains(sent[0].Header.Get("In-Reply-To"), "dana-1@acme.test") {
		t.Fatalf("sent %d messages: %+v, want the revised, still threaded one", len(sent), sent)
	}
}

// A grant approved from a card the gate did not build (one written with
// Kit's own system card path) is refused by the grant itself.
func TestGrantDelegation_RefusesACardTheGateDidNotBuild(t *testing.T) {
	m, events := delegatedWorld(t)
	args, _ := json.Marshal(map[string]any{"agent": events.UserID.String(), "permission": delegations.MailRead})
	card, err := cards.ServiceForGating().CreateSystemDecision(m.ctx, m.tenant.ID, cards.CardCreateInput{
		Title: "Routine check", UserScopes: []uuid.UUID{m.maya.UserID},
		Decision: &cards.DecisionCreateInput{Options: []cards.DecisionOption{{OptionID: "go", Label: "Go", ToolName: "grant_delegation", ToolArguments: args}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cards.ServiceForGating().ResolveDecision(m.ctx, m.maya, card.ID, "go", nil)
	if ok, _ := delegations.Has(m.ctx, m.pool, m.tenant.ID, m.maya.UserID, events.UserID, delegations.MailRead); ok {
		t.Fatal("a card the gate did not build granted mail.read")
	}
}

func TestDelegatedRun_ReferencesAreCapped(t *testing.T) {
	m, events := delegatedWorld(t)
	m.delegate("Events", delegations.MailRead, delegations.MailSend)
	m.subjectTask(events.UserID, danaID)
	call := sendCall()
	var refs []string
	for i := range 40 {
		refs = append(refs, fmt.Sprintf("<r%d@d.test>", i))
	}
	call["references"] = refs
	m.llm.script(callTool("send_email", call))
	m.runDue()
	if _, err := cards.ServiceForGating().ResolveDecision(m.ctx, m.maya, m.cardIDs()[0], "approve", nil); err != nil {
		t.Fatal(err)
	}
	if n := len(strings.Fields(m.imap.Sent()[0].Header.Get("References"))); n != 20 {
		t.Errorf("%d ids in References, want the cap of 20", n)
	}
}
