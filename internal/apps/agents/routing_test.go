package agents

// Who a Slack message in or near an agent's thread reaches. These are the
// cases where the wrong answer puts a person inside an agent's run, or an
// agent's run in front of the wrong person.

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// kitRequests collects the model calls Kit's own loop makes.
type kitRequests struct {
	mu   sync.Mutex
	reqs []anthropic.Request
}

func (k *kitRequests) add(r anthropic.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.reqs = append(k.reqs, r)
}

func (k *kitRequests) all() []anthropic.Request {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.reqs)
}

func (w *world) userCount() int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*) FROM users WHERE tenant_id = $1`, w.tenant.ID).Scan(&n); err != nil {
		w.t.Fatalf("counting users: %v", err)
	}
	return n
}

// While a run that started its own thread is still working, someone
// outside the task's role replies there, and a role member replies with
// an @mention. Neither may reach Kit's loop inside the agent's session:
// that put a stranger's turn in the agent's history and the agent's task
// in front of the stranger.
func TestRouting_RepliesInAnAgentsThreadMidRunNeverRunKitInItsSession(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	a := w.agent("Copywriter")
	w.homeChannel(a, "C0HOME")
	tk := w.assign("SECRET-NEWSLETTER-TITLE", a.UserID)

	var fired atomic.Bool
	kit := &kitRequests{}
	w.llm.route = func(req anthropic.Request) (anthropic.Response, bool) {
		step := strings.Count(requestText(t, req), `"type":"tool_result"`)
		if !isAgentRun(req) {
			kit.add(req)
			if step == 0 {
				return callTool(toolReplyInThread, map[string]any{"text": "KIT-ANSWERED"}), true
			}
			return say("ok"), true
		}
		if step == 0 {
			return callTool(toolReplyInThread, map[string]any{"text": "Starting."}), true
		}
		if fired.CompareAndSwap(false, true) {
			started := api.postsAs("Copywriter")[0].ts
			app := w.slackApp()
			reply := func(kind string, from *services.Caller, text string) {
				app.HandleSlackEvent(w.tenant.SlackTeamID, slackEventJSON(t, map[string]string{
					"type": kind, "channel_type": "channel", "user": w.slackID(from.UserID),
					"channel": "C0HOME", "thread_ts": started, "ts": "1700000700." + uuid.NewString()[:6], "text": text,
				}), kind)
			}
			reply("message", w.omar, "what are you working on?")
			// Slack delivers a reply that mentions Kit twice: as a
			// message, and as an app_mention.
			reply("message", w.maya, "<@U0KIT> what is this about?")
			reply("app_mention", w.maya, "<@U0KIT> what is this about?")
		}
		return callTool(toolFinishTaskRun, finish(OutcomeBlocked, "Which stories?")), true
	}
	w.runDue()
	if !fired.Load() {
		t.Fatal("the replies were never sent")
	}

	run := w.onlyRun()
	events, err := models.GetSessionEvents(w.ctx, w.pool, w.tenant.ID, *run.SessionID)
	if err != nil {
		t.Fatalf("loading the run's session: %v", err)
	}
	for _, e := range events {
		if strings.Contains(string(e.Data), "what are you working on") || strings.Contains(string(e.Data), "what is this about") {
			t.Errorf("a person's Slack reply was written into the agent run's session: %s", e.Data)
		}
	}
	// Omar's plain reply is nobody's. Maya's mention is a question for
	// Kit, answered in a conversation of its own that knows nothing of
	// the agent's work.
	reqs := kit.all()
	for _, r := range reqs {
		shown := requestText(t, r)
		if strings.Contains(shown, "what are you working on") {
			t.Error("the outsider's reply reached Kit's loop")
		}
		if strings.Contains(shown, "SECRET-NEWSLETTER-TITLE") || strings.Contains(shown, "Starting.") {
			t.Error("Kit's loop was run with the agent's task or transcript in front of it")
		}
	}
	if len(reqs) == 0 {
		t.Error("Maya's @mention should still reach Kit, in its own session")
	}
	_, taskEvents := w.taskNow(tk.ID)
	if c := append(saidBy(taskEvents, w.omar.UserID), saidBy(taskEvents, w.maya.UserID)...); len(c) != 0 {
		t.Errorf("replies that were not for the agent became comments: %q", c)
	}
}

// However a run's session came to be keyed to a Slack thread (an older
// build did it on purpose), Kit's loop refuses to continue it.
func TestRouting_KitNeverContinuesASessionThatBelongsToAnAgentRun(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	a := w.agent("Copywriter")
	tk := w.assign("Draft the newsletter", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, finish(OutcomeDone, "Drafted.")))
	w.runDue()
	run := w.onlyRun()
	const thread = "1700000042.000001"
	if err := models.UpdateSessionThreadTS(w.ctx, w.pool, w.tenant.ID, *run.SessionID, thread); err != nil {
		t.Fatalf("keying the run's session to a thread: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE sessions SET slack_channel_id = 'C0OLD' WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, *run.SessionID); err != nil {
		t.Fatalf("setting the session's channel: %v", err)
	}
	before := len(w.llm.calls())
	app := w.slackApp()
	for _, kind := range []string{"message", "app_mention"} {
		app.HandleSlackEvent(w.tenant.SlackTeamID, slackEventJSON(t, map[string]string{
			"type": kind, "channel_type": "channel", "user": w.slackID(w.maya.UserID),
			"channel": "C0OLD", "thread_ts": thread, "ts": "1700000800." + uuid.NewString()[:6], "text": "<@U0KIT> carry on",
		}), kind)
	}
	if n := len(w.llm.calls()) - before; n != 0 {
		t.Errorf("Kit's loop ran %d time(s) on a session that belongs to an agent run", n)
	}
	if left := api.standing(); len(left) != 0 {
		t.Errorf("Kit posted from inside the agent's session: %+v", left)
	}
	_ = tk
}

// One reply goes only where it is clearly wanted: to the tasks an agent is
// blocked on, a few at most; or to the one open task. "thanks!" under six
// tasks used to start six runs.
func TestRouting_AReplyGoesToBlockedTasksOrTheOnlyOpenOneAndNoFurther(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	a := w.agent("Copywriter")
	b := w.agent("Editor")
	var all []*task.Task
	for range 3 {
		all = append(all, w.askedInSlack("A task", a.UserID), w.askedInSlack("B task", b.UserID))
	}
	commentedOn := func() int {
		n := 0
		for _, tk := range all {
			_, events := w.taskNow(tk.ID)
			n += len(saidBy(events, w.maya.UserID))
		}
		return n
	}

	// Six tasks being worked, none waiting on anyone: nobody's.
	ts := w.threadReply(w.maya.UserID, "thanks!")
	if n := commentedOn(); n != 0 {
		t.Fatalf("a reply under six tasks in progress became %d comment(s), want none", n)
	}
	if log := api.reactionLog(askedChannel, ts); len(log) != 0 {
		t.Errorf("a reply that was not taken was marked as taken: %v", log)
	}

	// All six end blocked. A reply reaches at most three of them.
	w.llm.route = func(anthropic.Request) (anthropic.Response, bool) {
		return callTool(toolFinishTaskRun, finish(OutcomeBlocked, "need info")), true
	}
	for range 8 {
		w.runDue()
	}
	w.llm.route = nil
	runsBefore := len(w.runs())
	callsBefore := len(w.llm.calls())
	ts = w.threadReply(w.maya.UserID, "It is on Thursday.")
	if n := commentedOn(); n != maxReplyTasks {
		t.Errorf("a reply under six blocked tasks became %d comment(s), want %d", n, maxReplyTasks)
	}
	if n := len(w.runs()) - runsBefore; n != maxReplyTasks {
		t.Errorf("one reply queued %d run(s), want %d", n, maxReplyTasks)
	}
	if n := len(w.llm.calls()) - callsBefore; n != 0 {
		t.Errorf("routing made %d model call(s)", n)
	}
	if log := api.reactionLog(askedChannel, ts); !slices.Equal(log, []string{"+" + reactionTaken}) {
		t.Errorf("reactions on the taken reply = %v, want one taken mark", log)
	}
}

func TestReplyTargets(t *testing.T) {
	mk := func(statuses ...string) []task.Task {
		var out []task.Task
		for _, s := range statuses {
			out = append(out, task.Task{ID: uuid.New(), Status: s})
		}
		return out
	}
	cases := []struct {
		name string
		open []task.Task
		want int
	}{
		{"nothing open", nil, 0},
		{"the only open task", mk("open"), 1},
		{"two in progress", mk("open", "in_progress"), 0},
		{"one blocked among several", mk("open", "blocked", "in_progress"), 1},
		{"more blocked than the cap", mk("blocked", "blocked", "blocked", "blocked", "blocked"), maxReplyTasks},
	}
	for _, tc := range cases {
		got := replyTargets(tc.open)
		if len(got) != tc.want {
			t.Errorf("%s: %d target(s), want %d", tc.name, len(got), tc.want)
		}
		for _, g := range got {
			if len(tc.open) > 1 && g.Status != "blocked" {
				t.Errorf("%s: picked a task that is %s", tc.name, g.Status)
			}
		}
	}
}

// Writing in an agent's thread is not signing up to Kit, and a role in
// Kit does not make a guest or an outside collaborator someone who steers
// an agent.
func TestRouting_ThreadReplyFromSomeoneKitDoesNotKnowOrAGuestIsDropped(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	a := w.agent("Copywriter")
	tk := w.askedInSlack("Trivia post", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, finish(OutcomeBlocked, "Which night?")))
	w.runDue()
	users, calls := w.userCount(), len(w.llm.calls())

	w.threadReplyAs("U0NEVERSEEN", "Make it about pizza.")
	if got := w.userCount(); got != users {
		t.Errorf("users = %d, was %d: a plain reply in an agent's thread created a user", got, users)
	}

	// Gia is in the marketing role in Kit, but a guest in the workspace;
	// Xavier is there through Slack Connect.
	gia := w.person("Gia Guest", roleMarketing)
	xavier := w.person("Xavier External", roleMarketing)
	api.people = map[string]map[string]any{
		w.slackID(gia.UserID):    {"is_restricted": true},
		w.slackID(xavier.UserID): {"is_stranger": true},
	}
	w.threadReply(gia.UserID, "Thursday.")
	w.threadReply(xavier.UserID, "Friday.")

	_, events := w.taskNow(tk.ID)
	for _, e := range events {
		if e.FromSlack() {
			t.Errorf("a reply that should have been dropped became a comment: %q", e.Content)
		}
	}
	if n := len(w.runs()); n != 1 {
		t.Errorf("runs = %d, want 1: none of those replies should wake the agent", n)
	}
	if n := len(w.llm.calls()) - calls; n != 0 {
		t.Errorf("dropped replies made %d model call(s)", n)
	}
}

// An edit re-delivers its mention and is not someone asking again.
// Another app's post that mentions Kit (a Workflow Builder step that says
// "@Kit ...") is a request, as it was before agents existed. Kit's own
// posts, an agent's persona included, are dropped before they get here,
// by the Slack handler, which has the envelope that says who Kit is
// (internal/slack/handler_test.go).
func TestRouting_EditedMentionsAreIgnoredAndOtherAppsAreAnswered(t *testing.T) {
	w := newWorld(t)
	w.useFakeSlack()
	app := w.slackApp()
	mention := func(extra map[string]string) {
		ev := map[string]string{
			"type": "app_mention", "user": w.slackID(w.maya.UserID), "channel": "C0ANY",
			"ts": "1700000900." + uuid.NewString()[:6], "text": "<@U0KIT> hello",
		}
		maps.Copy(ev, extra)
		app.HandleSlackEvent(w.tenant.SlackTeamID, slackEventJSON(t, ev), "app_mention")
	}
	mention(map[string]string{"subtype": "message_changed"})
	mention(map[string]string{"subtype": "message_deleted"})
	if n := len(w.llm.calls()); n != 0 {
		t.Fatalf("an edited or deleted mention ran Kit's loop %d time(s)", n)
	}
	for i, extra := range []map[string]string{
		{"bot_id": "B0FLOW", "app_id": "A0FLOW"},
		{"bot_id": "B0FLOW", "app_id": "A0FLOW", "subtype": "bot_message"},
	} {
		mention(extra)
		if n := len(w.llm.calls()); n != i+1 {
			t.Errorf("after %d mention(s) from another app Kit's loop had run %d time(s)", i+1, n)
		}
	}
}

// A person is waiting on an interactive reply. When the model is rate
// limited with a long retry-after, Kit says so within its small retry
// budget instead of holding the conversation for minutes.
func TestRouting_RateLimitedReplyToAPersonGivesUpWithinItsBudget(t *testing.T) {
	w := newWorld(t)
	api := w.useFakeSlack()
	w.llm.refuse = func(anthropic.Request) (int, string) { return 429, "45" }

	start := time.Now()
	w.slackApp().HandleSlackEvent(w.tenant.SlackTeamID, slackEventJSON(t, map[string]string{
		"type": "app_mention", "user": w.slackID(w.maya.UserID), "channel": "C0ANY",
		"ts": "1700001000.000001", "text": "<@U0KIT> hello",
	}), "app_mention")

	if took := time.Since(start); took > anthropic.InteractiveRetryBudget {
		t.Fatalf("a rate-limited reply held the person for %s", took.Round(time.Second))
	}
	if n := len(w.llm.calls()); n != 1 {
		t.Errorf("model calls = %d, want 1: a 45s retry-after is past an interactive budget", n)
	}
	told := false
	for _, p := range api.standing() {
		told = told || strings.Contains(p.str("text"), "start a new thread")
	}
	if !told {
		t.Errorf("the person should be told, got posts %+v", api.standing())
	}
}

// Nothing is created when any task in a handoff is bad; and when one
// fails part way for a reason nobody could check first, the error names
// what was created so it is not handed over twice.
func TestHandoff_ValidatesEverythingFirstAndNamesWhatWasCreated(t *testing.T) {
	w := newWorld(t)
	c := w.agent("Copywriter")

	out, isErr := w.mcp(w.maya, toolHandoff, map[string]any{"agent": "Copywriter", "tasks": []any{
		map[string]any{"title": "First"},
		map[string]any{"title": "Second", "priority": "bogus"},
	}})
	if !isErr || !strings.Contains(out, `task 2: priority "bogus"`) {
		t.Errorf("isErr=%v out=%q, want a refusal naming the bad task", isErr, out)
	}
	if got := w.tasksAssignedTo(c); len(got) != 0 {
		t.Fatalf("a refused handoff created %q: the good task ran while the caller was told it failed", got)
	}
	if n := len(w.runs()); n != 0 {
		t.Fatalf("a refused handoff queued %d run(s)", n)
	}

	orig := createTask
	t.Cleanup(func() { createTask = orig })
	n := 0
	createTask = func(ctx context.Context, cl *services.Caller, in task.CreateInput) (*task.Task, error) {
		if n++; n == 2 {
			return nil, errors.New("database went away")
		}
		return orig(ctx, cl, in)
	}
	out, isErr = w.mcp(w.maya, toolHandoff, map[string]any{"agent": "Copywriter", "tasks": []any{
		map[string]any{"title": "First"}, map[string]any{"title": "Second"}, map[string]any{"title": "Third"},
	}})
	made := w.tasksAssignedTo(c)
	if !isErr || !slices.Equal(made, []string{"First"}) {
		t.Fatalf("isErr=%v tasks=%q, want an error after the first task", isErr, made)
	}
	var id uuid.UUID
	if err := w.pool.QueryRow(w.ctx, `SELECT id FROM app_tasks WHERE tenant_id = $1 AND title = 'First'`, w.tenant.ID).Scan(&id); err != nil {
		t.Fatalf("finding the created task: %v", err)
	}
	for _, want := range []string{"database went away", "1 of 3", id.String(), "First", "Do not hand those over again"} {
		if !strings.Contains(out, want) {
			t.Errorf("partial handoff error missing %q: %s", want, out)
		}
	}
}

// An agent posts in Slack under its name, so it can't take the bot's name
// or a person's.
func TestAgentNames_CannotPassForTheBotOrAPerson(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{"Kit", "kit", "Slackbot", "maya marketing", " Ada Admin "} {
		if out, isErr := w.mcp(w.admin, "create_agent", map[string]any{"name": name, "description": "x"}); !isErr {
			t.Errorf("create_agent accepted the name %q: %s", name, out)
		}
	}
	w.agent("Copywriter")
	for _, name := range []string{"KIT", "Omar Outsider"} {
		if out, isErr := w.mcp(w.admin, "update_agent", map[string]any{"agent": "Copywriter", "name": name}); !isErr {
			t.Errorf("update_agent accepted the name %q: %s", name, out)
		}
	}
	// A change of case, or any other edit, is not a rename to check.
	w.mustMCP(w.admin, "update_agent", map[string]any{"agent": "Copywriter", "name": "copywriter"})
	w.mustMCP(w.admin, "update_agent", map[string]any{"agent": "copywriter", "description": "Write copy."})
	if list, _ := w.svc.List(w.ctx, w.admin); len(list) != 1 {
		t.Errorf("agents = %d, want only the Copywriter", len(list))
	}
}
