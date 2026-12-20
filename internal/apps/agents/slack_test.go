package agents

// How a run shows up in Slack: status reactions on the message that
// asked, replies in a thread becoming task comments, the persona on
// approved posts, and where a run with no thread replies.

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/task"
)

const (
	askedChannel = "C0ASKED"
	askedTS      = "1700000000.000100"
)

// askedInSlack creates a marketing task assigned to an agent that was
// asked for in a Slack thread, as Maya.
func (w *world) askedInSlack(title string, agentID uuid.UUID) *task.Task {
	w.t.Helper()
	tk, err := task.Service().Create(w.ctx, w.maya, task.CreateInput{
		Title: title, RoleName: roleMarketing, AssigneeUserID: &agentID,
		OriginSlackChannel: askedChannel, OriginSlackThreadTS: askedTS, OriginSlackMessageTS: askedTS,
	})
	if err != nil {
		w.t.Fatalf("creating task: %v", err)
	}
	return tk
}

// threadReply delivers a plain reply in the asked thread from a person:
// a message event, with nobody mentioned.
func (w *world) threadReply(from uuid.UUID, text string) (ts string) {
	w.t.Helper()
	return w.threadReplyAs(w.slackID(from), text)
}

// threadReplyAs is threadReply for any Slack user id, known to Kit or not.
func (w *world) threadReplyAs(slackUserID, text string) (ts string) {
	w.t.Helper()
	ts = "1700000500." + uuid.NewString()[:6]
	w.slackApp().HandleSlackEvent(w.tenant.SlackTeamID, slackEventJSON(w.t, map[string]string{
		"type": "message", "channel_type": "channel", "user": slackUserID,
		"channel": askedChannel, "thread_ts": askedTS, "ts": ts, "text": text,
	}), "message")
	return ts
}

// saidBy is what a person wrote on a task, leaving out the "Created task"
// entry the task service logs under whoever created it.
func saidBy(events []task.TaskEvent, author uuid.UUID) []string {
	return slices.DeleteFunc(commentsBy(events, author), func(c string) bool { return c == "Created task" })
}

func finish(outcome, summary string) map[string]any {
	return map[string]any{"summary": summary, "outcome": outcome}
}

// A run that ends blocked leaves a warning on the message that asked. The
// answer, given as a reply in the thread, becomes a comment on the task
// and wakes the agent without any model deciding where it should go.
func TestSlack_BlockedWarnsThenAThreadReplyCommentsAndWakesWithNoModelCall(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	a := w.agent("Copywriter")
	tk := w.askedInSlack("Trivia post", a.UserID)

	w.llm.script(callTool(toolFinishTaskRun, finish(OutcomeBlocked, "Which night is trivia?")))
	w.runDue()
	if log := api.reactionLog(askedChannel, askedTS); !slices.Equal(log, []string{"+eyes", "-eyes", "+warning"}) {
		t.Fatalf("reactions after a blocked run = %v, want eyes, then a warning in their place", log)
	}

	// Maya answers in the thread. Nobody is mentioned, so this is a plain
	// message event.
	before := len(w.llm.calls())
	replyTS := w.threadReply(w.maya.UserID, "Trivia is on Thursday.")
	if n := len(w.llm.calls()) - before; n != 0 {
		t.Fatalf("routing the reply made %d model call(s), want none", n)
	}
	_, events := w.taskNow(tk.ID)
	// Her words exactly: where they were said is kept beside the comment.
	if c := saidBy(events, w.maya.UserID); !slices.Equal(c, []string{"Trivia is on Thursday."}) {
		t.Fatalf("Maya's comments on the task = %q, want her reply and nothing added to it", c)
	}
	if last := events[len(events)-1]; !last.FromSlack() || last.NewValue != task.SlackSource(askedChannel, replyTS) {
		t.Errorf("the comment should record the Slack reply it came from, got source %q", last.NewValue)
	}
	// She can see it landed.
	if log := api.reactionLog(askedChannel, replyTS); !slices.Equal(log, []string{"+" + reactionTaken}) {
		t.Errorf("reactions on the reply = %v, want the taken mark", log)
	}
	runs := w.runs()
	if len(runs) != 2 || runs[1].Status != StatusQueued || runs[1].Trigger != TriggerComment {
		t.Fatalf("runs = %+v, want a second one queued by the comment", runs)
	}
	if left := api.standing(); len(left) != 0 {
		t.Errorf("Kit answered the reply itself: %+v", left)
	}

	w.llm.script(callTool(toolFinishTaskRun, finish(OutcomeDone, "Posted for Thursday.")))
	w.runDue()
	calls := w.llm.calls()
	if shown := requestText(t, calls[len(calls)-1]); !strings.Contains(shown, "Maya Marketing (replying in the Slack thread): Trivia is on Thursday.") {
		t.Error("the woken run should be shown the reply, marked as said in the Slack thread")
	}
	if got, _ := w.taskNow(tk.ID); got.Status != "done" {
		t.Fatalf("task = %s, want done", got.Status)
	}
	if on := api.reactionsOn(askedChannel, askedTS); len(on) != 1 || !on["white_check_mark"] {
		t.Errorf("reactions left = %v (log %v), want the warning replaced by a check mark",
			on, api.reactionLog(askedChannel, askedTS))
	}

	// With the work closed, a later reply in the thread is nobody's:
	// not a comment, and not a question for Kit either.
	before = len(w.llm.calls())
	w.threadReply(w.maya.UserID, "Thanks!")
	_, events = w.taskNow(tk.ID)
	if c := saidBy(events, w.maya.UserID); len(c) != 1 {
		t.Errorf("a reply after the task closed was added as a comment: %q", c)
	}
	if n := len(w.llm.calls()) - before; n != 0 {
		t.Errorf("a reply after the task closed made %d model call(s)", n)
	}
}

// A reply only becomes a comment if its author could have commented by
// hand, and a reply that mentions someone is left to whoever it mentions.
func TestSlack_ThreadReplyFromOutsideTheRoleOrMentioningSomeoneIsNotTaken(t *testing.T) {
	w := newWorld(t)
	w.useFakeSlack()
	a := w.agent("Copywriter")
	tk := w.askedInSlack("Trivia post", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, finish(OutcomeBlocked, "Which night?")))
	w.runDue()
	calls := len(w.llm.calls())

	w.threadReply(w.omar.UserID, "Make it about pizza instead.")
	w.threadReply(w.maya.UserID, "<@U0SOMEONE> do you know which night?")

	_, events := w.taskNow(tk.ID)
	if c := append(saidBy(events, w.maya.UserID), saidBy(events, w.omar.UserID)...); len(c) != 0 {
		t.Errorf("replies that should not have been taken became comments: %q", c)
	}
	if n := len(w.runs()); n != 1 {
		t.Errorf("runs = %d, want 1: neither reply should wake the agent", n)
	}
	if n := len(w.llm.calls()) - calls; n != 0 {
		t.Errorf("replies nobody addressed to Kit made %d model call(s)", n)
	}
}

// One message asked for two things. The eyes stay until both are done.
func TestSlack_ReactionsWaitForEveryTaskTheMessageAskedFor(t *testing.T) {
	w := newWorld(t) // one run at a time, so the order is fixed
	api := w.useFakeSlack()
	a := w.agent("Copywriter")
	w.askedInSlack("Post one", a.UserID)
	w.askedInSlack("Post two", a.UserID)

	w.llm.script(callTool(toolFinishTaskRun, finish(OutcomeDone, "One is done.")))
	w.runDue()
	if on := api.reactionsOn(askedChannel, askedTS); len(on) != 1 || !on["eyes"] {
		t.Fatalf("with one of two done, reactions = %v, want still eyes", on)
	}
	w.llm.script(callTool(toolFinishTaskRun, finish(OutcomeDone, "Two is done.")))
	w.runDue()
	if on := api.reactionsOn(askedChannel, askedTS); len(on) != 1 || !on["white_check_mark"] {
		t.Fatalf("with both done, reactions = %v, want the check mark", on)
	}
}

// A post a person approved still goes out as the agent that wrote it.
func TestSlack_ApprovedGateCallPostsUnderTheAgentsPersona(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Poster", "post_to_channel")
	w.persona(a, ":mega:")
	w.assign("Announce trivia night", a.UserID)

	w.llm.script(callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Trivia is Thursday at 7!"}))
	w.runDue()
	pending := w.pendingCards()
	if len(pending) != 1 || len(w.slack.Captured) != 0 {
		t.Fatalf("want one approval card and nothing posted yet; cards %d, posts %+v", len(pending), w.slack.Captured)
	}
	if _, err := cards.ServiceForGating().ResolveDecision(w.ctx, w.maya, pending[0].ID, "approve", nil); err != nil {
		t.Fatalf("approving: %v", err)
	}
	if len(w.slack.Captured) != 1 {
		t.Fatalf("posts after approval = %+v, want exactly one", w.slack.Captured)
	}
	post := w.slack.Captured[0]
	if post.Channel != "C0PROMO" || post.Text != "Trivia is Thursday at 7!" {
		t.Errorf("approved post = %+v", post)
	}
	if post.Username != "Promo Poster" || post.IconEmoji != ":mega:" {
		t.Errorf("approved post went out as %q %q, want the agent's name and icon", post.Username, post.IconEmoji)
	}

	// A card no agent's run filed gets the plain client back.
	if got := PersonaForCard(w.ctx, w.tenant.ID, uuid.New(), w.slack); got != w.slack {
		t.Error("a card with no agent behind it should post as plain Kit")
	}
}

// A workspace that installed Kit before chat:write.customize refuses the
// persona. The run's reply still goes out, as plain Kit, and the run is
// none the wiser.
func TestSlack_RunStillRepliesWhenTheWorkspaceLacksThePersonaScope(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	api.refuse = func(c slackCall) string {
		if c.method == "chat.postMessage" && c.str("username") != "" {
			return "missing_scope"
		}
		return ""
	}
	a := w.agent("Copywriter")
	w.askedInSlack("Trivia post", a.UserID)

	w.llm.script(
		callTool(toolReplyInThread, map[string]any{"text": "Here is the draft."}),
		callTool(toolFinishTaskRun, finish(OutcomeDone, "Drafted.")),
	)
	w.runDue()

	if run := w.onlyRun(); run.Status != StatusCompleted {
		t.Fatalf("run = %s (error %q), want completed", run.Status, run.Error)
	}
	posts := api.posts()
	if len(posts) != 2 {
		t.Fatalf("chat.postMessage calls = %d, want 2 (refused as the persona, then plain)", len(posts))
	}
	if posts[0].str("username") != "Copywriter" {
		t.Errorf("first attempt should carry the persona: %v", posts[0].payload)
	}
	if posts[1].str("username") != "" || posts[1].str("icon_emoji") != "" || posts[1].str("text") != "Here is the draft." ||
		posts[1].str("thread_ts") != askedTS {
		t.Errorf("retry should be the same message without the persona: %v", posts[1].payload)
	}
	if !strings.Contains(requestText(t, w.llm.calls()[1]), "Message sent") {
		t.Error("the run should be told its reply went out")
	}
}

// A task nobody asked for in Slack has no thread. If an admin gave the
// agent a home channel, the run replies there: its first post starts a
// thread, which becomes the task's at once, so later runs and human
// replies meet in it. The run's session is never keyed to that thread.
func TestSlack_RunWithNoThreadStartsOneInItsHomeChannel(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	a := w.agent("Copywriter")
	w.homeChannel(a, "C0HOME")
	tk := w.assign("Draft the newsletter", a.UserID)

	// While the run is still working, right after its first post: the
	// thread is already the task's, and no session answers to it.
	var midRun struct {
		checked     bool
		taskThread  string
		sessionKeys bool
	}
	w.llm.script(
		callTool(toolReplyInThread, map[string]any{"text": "Starting on the newsletter."}),
		callTool(toolFinishTaskRun, finish(OutcomeBlocked, "Which stories go in?")),
	)
	w.llm.onCall = func(n int) {
		if n != 2 {
			return
		}
		got, _ := w.taskNow(tk.ID)
		midRun.checked, midRun.taskThread = true, got.OriginSlackThreadTS
		midRun.sessionKeys, _ = w.sessionByThread("C0HOME", got.OriginSlackThreadTS)
	}
	w.runDue()
	w.llm.onCall = nil

	first := w.llm.calls()[0]
	if !slices.Contains(offered(first), toolReplyInThread) {
		t.Fatal("a run whose agent has a home channel should be offered reply_in_thread")
	}
	if !strings.Contains(requestText(t, first), "your home Slack channel") {
		t.Error("the run should be told its reply goes to its home channel, not to a thread it was asked in")
	}
	posts := api.postsAs("Copywriter")
	if len(posts) != 1 || posts[0].str("channel") != "C0HOME" || posts[0].str("thread_ts") != "" {
		t.Fatalf("first reply = %+v, want a new top-level post in the home channel", posts)
	}
	started := posts[0].ts
	if !midRun.checked || midRun.taskThread != started {
		t.Errorf("mid-run, the task's thread = %q, want it recorded as soon as the post went out (%s)", midRun.taskThread, started)
	}
	if midRun.sessionKeys {
		t.Error("mid-run, a session is keyed to the agent's Slack thread: Kit's loop could be run inside it")
	}
	got, _ := w.taskNow(tk.ID)
	if got.OriginSlackChannel != "C0HOME" || got.OriginSlackThreadTS != started {
		t.Fatalf("task thread = %s/%s, want the thread the run started (%s)", got.OriginSlackChannel, got.OriginSlackThreadTS, started)
	}
	if got.OriginSlackMessageTS != "" {
		t.Errorf("origin message = %q: nobody asked in Slack, so there is nothing to react to", got.OriginSlackMessageTS)
	}
	if bound, err := w.sessionByThread("C0HOME", started); err != nil || bound {
		t.Errorf("a session is keyed to the agent's Slack thread after the run (err %v)", err)
	}

	// Maya answers in that thread; the next run replies in it too.
	w.slackApp().HandleSlackEvent(w.tenant.SlackTeamID, slackEventJSON(t, map[string]string{
		"type": "message", "channel_type": "channel", "user": w.slackID(w.maya.UserID),
		"channel": "C0HOME", "thread_ts": started, "ts": "1700000600.000001", "text": "The trivia recap and the new menu.",
	}), "message")
	_, events := w.taskNow(tk.ID)
	if c := saidBy(events, w.maya.UserID); !slices.Equal(c, []string{"The trivia recap and the new menu."}) {
		t.Fatalf("Maya's reply in the agent's thread should be a comment, got %q", c)
	}
	w.llm.script(
		callTool(toolReplyInThread, map[string]any{"text": "Draft is ready."}),
		callTool(toolFinishTaskRun, finish(OutcomeDone, "Drafted.")),
	)
	w.runDue()
	posts = api.postsAs("Copywriter")
	if len(posts) != 2 || posts[1].str("channel") != "C0HOME" || posts[1].str("thread_ts") != started {
		t.Fatalf("second run's reply = %+v, want it in the thread the first run started", posts)
	}
}

// With no thread and no home channel an agent says nothing in Slack, even
// when the task's role has Slack channels set up: those are the channels
// the role may search through Kit, which can be #general, and say nothing
// about who should see the agent's work.
func TestSlack_RunWithNoThreadAndNoHomeChannelStaysOutOfSlack(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	a := w.agent("Copywriter")
	w.roleChannel(roleMarketing, "C0GENERAL")
	tk := w.assign("Draft the newsletter", a.UserID)

	w.llm.script(
		callTool(toolReplyInThread, map[string]any{"text": "Posting this where I should not."}),
		callTool(toolFinishTaskRun, finish(OutcomeDone, "Drafted; the draft is in this comment.")),
	)
	w.runDue()

	if slices.Contains(offered(w.llm.calls()[0]), toolReplyInThread) {
		t.Error("a run with nowhere of its own to reply should not be offered reply_in_thread")
	}
	if posts := api.posts(); len(posts) != 0 {
		t.Errorf("the run posted in Slack: %+v", posts)
	}
	got, events := w.taskNow(tk.ID)
	if got.OriginSlackChannel != "" || got.Status != "done" {
		t.Errorf("task = %s with thread channel %q, want done and no Slack thread", got.Status, got.OriginSlackChannel)
	}
	if c := commentsBy(events, a.UserID); len(c) != 1 {
		t.Errorf("the agent's work should be on the task as its summary, got %q", c)
	}
}

// The home channel is an admin's explicit choice and has to be a channel.
func TestHomeChannel_SetByAdminOnBothSurfacesAndValidated(t *testing.T) {
	w := newWorld(t)
	out := w.mustMCP(w.admin, "create_agent", map[string]any{
		"name": "Copywriter", "description": "Write promo copy.", "home_channel": "C0HOME",
	})
	if !strings.Contains(out, "Home channel: C0HOME") {
		t.Errorf("create_agent should show the home channel: %s", out)
	}
	for _, bad := range []string{"#marketing", "marketing", "D0DIRECT", "U0PERSON"} {
		if out, isErr := w.mcp(w.admin, "update_agent", map[string]any{"agent": "Copywriter", "home_channel": bad}); !isErr {
			t.Errorf("home_channel %q should be refused, got: %s", bad, out)
		}
	}
	// The same field from Kit's own loop; an empty string clears it.
	loop, err := w.loopTool(w.admin, "update_agent", map[string]any{"agent": "Copywriter", "home_channel": ""})
	if err != nil || !strings.Contains(loop, "Home channel: none") {
		t.Errorf("clearing the home channel from the loop: err %v, out %s", err, loop)
	}
	if d, _ := w.svc.Get(w.ctx, w.admin, "Copywriter"); d.HomeChannel != "" {
		t.Errorf("home channel = %q after clearing", d.HomeChannel)
	}
	if out, isErr := w.mcp(w.maya, "update_agent", map[string]any{"agent": "Copywriter", "home_channel": "C0HOME"}); !isErr {
		t.Errorf("a non-admin set a home channel: %s", out)
	}
}

// roleChannel sets up a Slack channel for a role to search, as
// configure_slack_channel does.
func (w *world) roleChannel(role, channelID string) {
	w.t.Helper()
	// A task in the role makes sure its scope row exists.
	probe, err := task.Service().Create(w.ctx, w.admin, task.CreateInput{Title: "scope probe", RoleName: role})
	if err != nil {
		w.t.Fatalf("creating probe task: %v", err)
	}
	var id uuid.UUID
	if err := w.pool.QueryRow(w.ctx, `
		INSERT INTO app_slack_channels (tenant_id, slack_channel_id, channel_name)
		VALUES ($1, $2, $3) RETURNING id`, w.tenant.ID, channelID, role+"-team").Scan(&id); err != nil {
		w.t.Fatalf("creating channel: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx, `
		INSERT INTO app_slack_channel_scopes (tenant_id, channel_id, scope_id) VALUES ($1, $2, $3)`,
		w.tenant.ID, id, probe.ScopeID); err != nil {
		w.t.Fatalf("scoping channel: %v", err)
	}
}

// sessionByThread reports whether any session is keyed to a Slack thread.
func (w *world) sessionByThread(channel, threadTS string) (bool, error) {
	var found bool
	err := w.pool.QueryRow(w.ctx, `
		SELECT EXISTS (SELECT 1 FROM sessions
			WHERE tenant_id = $1 AND slack_channel_id = $2 AND slack_thread_ts = $3)`,
		w.tenant.ID, channel, threadTS).Scan(&found)
	return found, err
}
