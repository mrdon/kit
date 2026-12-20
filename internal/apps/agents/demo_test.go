package agents

// The P2 demo of docs/agent-swarm.md, end to end: a Slack message asks the
// Copywriter for two posts, and what comes back is two runs working at
// once, each answering in the thread under the Copywriter's name and
// filing a card with its draft, with the status reactions on the message
// that asked.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/task"
)

const (
	demoChannel = "C0MKTG"
	demoAskedTS = "1700000100.000100"
	demoPostOne = "Trivia night Instagram post one"
	demoPostTwo = "Trivia night Instagram post two"
)

// nextFriday is the Friday the request means: the coming one, never a
// date written into the test.
func nextFriday() time.Time {
	d := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
	for d.Weekday() != time.Friday {
		d = d.AddDate(0, 0, 1)
	}
	return d
}

// demoModel answers the model calls of the demo by what each request is:
// Kit's loop splitting the request into a handoff, or one of the two runs
// working its post. The runs' first calls wait for each other, which they
// can only do if they are running at the same time.
type demoModel struct {
	due      string
	together *meeting
}

func (d *demoModel) route(t *testing.T) func(anthropic.Request) (anthropic.Response, bool) {
	return func(req anthropic.Request) (anthropic.Response, bool) {
		text := requestText(t, req)
		step := strings.Count(text, `"type":"tool_result"`)
		if !isAgentRun(req) {
			return d.kit(step), true
		}
		title := demoPostOne
		if strings.Contains(text, demoPostTwo) {
			title = demoPostTwo
		}
		return d.run(title, step), true
	}
}

func (d *demoModel) kit(step int) anthropic.Response {
	if step > 0 {
		return callTool(toolReplyInThread, map[string]any{"text": "Copywriter is on it."})
	}
	return callTool(toolHandoff, map[string]any{
		"agent": "Copywriter",
		"tasks": []any{
			map[string]any{"title": demoPostOne, "description": "Instagram post for Friday's trivia night.", "due_date": d.due},
			map[string]any{"title": demoPostTwo, "description": "A second, different Instagram post for Friday's trivia night.", "due_date": d.due},
		},
	})
}

func (d *demoModel) run(title string, step int) anthropic.Response {
	draft := "Draft for " + title + ": Think you know it all? Prove it Friday."
	switch step {
	case 0:
		d.together.arrive()
		return callTool(toolReplyInThread, map[string]any{"text": draft})
	case 1:
		return callTool("create_decision", map[string]any{
			"title": "Use this? " + title, "context": draft, "recommended_option_id": "use",
			"options": []any{
				map[string]any{"option_id": "use", "label": "Use it"},
				map[string]any{"option_id": "redo", "label": "Try again", "sort_order": 1},
			},
		})
	}
	return callTool(toolFinishTaskRun, map[string]any{"summary": "Draft is in the thread and on a card.", "outcome": OutcomeDone})
}

// demo is the world the demo runs in.
type demo struct {
	*world
	slackAPI   *fakeSlack
	copywriter *AgentDetail
	model      *demoModel
}

func newDemo(t *testing.T) *demo {
	t.Helper()
	w := newParallelWorld(t)
	d := &demo{world: w, slackAPI: w.useFakeSlack()}
	d.copywriter = w.agent("Copywriter", "create_decision")
	w.persona(d.copywriter, ":writing_hand:")
	d.model = &demoModel{due: nextFriday().Format("2006-01-02"), together: newMeeting(2)}
	w.llm.route = d.model.route(t)
	return d
}

// ask delivers a Slack message from Maya that mentions Kit in a channel.
func (d *demo) ask(text string) {
	d.t.Helper()
	d.slackApp().HandleSlackEvent(d.tenant.SlackTeamID, slackEventJSON(d.t, map[string]string{
		"type": "app_mention", "user": d.slackID(d.maya.UserID), "channel": demoChannel,
		"ts": demoAskedTS, "text": "<@U0KIT> " + text,
	}), "app_mention")
}

// kitCalls returns the model calls Kit's own loop made.
func (d *demo) kitCalls() []anthropic.Request {
	var out []anthropic.Request
	for _, c := range d.llm.calls() {
		if !isAgentRun(c) {
			out = append(out, c)
		}
	}
	return out
}

// assertHandedOff checks the request became two tasks on the Copywriter's
// desk that remember where they were asked, and returns them.
func (d *demo) assertHandedOff() []task.Task {
	d.t.Helper()
	tasks, err := task.Service().ByOriginThread(d.ctx, d.tenant.ID, demoChannel, demoAskedTS)
	if err != nil {
		d.t.Fatalf("loading tasks: %v", err)
	}
	if len(tasks) != 2 {
		d.t.Fatalf("tasks from the request = %d, want 2: one per post", len(tasks))
	}
	titles := []string{tasks[0].Title, tasks[1].Title}
	slices.Sort(titles)
	if !slices.Equal(titles, []string{demoPostOne, demoPostTwo}) {
		d.t.Errorf("task titles = %q", titles)
	}
	for _, tk := range tasks {
		if tk.AssigneeUserID == nil || *tk.AssigneeUserID != d.copywriter.UserID {
			d.t.Errorf("task %q is not assigned to the Copywriter", tk.Title)
		}
		if tk.OriginSlackMessageTS != demoAskedTS {
			d.t.Errorf("task %q origin message = %q, want the message that asked", tk.Title, tk.OriginSlackMessageTS)
		}
		if tk.DueDate == nil || tk.DueDate.Format("2006-01-02") != d.model.due {
			d.t.Errorf("task %q due = %v, want %s", tk.Title, tk.DueDate, d.model.due)
		}
	}
	if log := d.slackAPI.reactionLog(demoChannel, demoAskedTS); len(log) != 0 {
		d.t.Errorf("reactions before any run started: %v", log)
	}
	if got := len(d.runs()); got != 2 {
		d.t.Fatalf("runs queued = %d, want 2", got)
	}
	return tasks
}

// assertWorked checks what the two runs did once the scheduler ran them.
func (d *demo) assertWorked(tasks []task.Task) {
	d.t.Helper()
	if !d.model.together.met() {
		d.t.Fatal("the two runs never had a model call in flight at the same time: they did not run in parallel")
	}
	for _, r := range d.runs() {
		if r.Status != StatusCompleted {
			d.t.Errorf("run status = %s (error %q), want completed", r.Status, r.Error)
		}
	}
	for _, tk := range tasks {
		if got, _ := d.taskNow(tk.ID); got.Status != "done" {
			d.t.Errorf("task %q = %s, want done", tk.Title, got.Status)
		}
	}

	// Each run answered where it was asked, as the Copywriter.
	posts := d.slackAPI.postsAs("Copywriter")
	if len(posts) != 2 {
		d.t.Fatalf("posts as Copywriter = %d, want one per run; all posts: %+v", len(posts), d.slackAPI.posts())
	}
	var said []string
	for _, p := range posts {
		if p.str("channel") != demoChannel || p.str("thread_ts") != demoAskedTS {
			d.t.Errorf("post went to %s/%s, want the thread it was asked in", p.str("channel"), p.str("thread_ts"))
		}
		if p.str("icon_emoji") != ":writing_hand:" {
			d.t.Errorf("post icon_emoji = %q, want the Copywriter's icon", p.str("icon_emoji"))
		}
		said = append(said, p.str("text"))
	}
	slices.Sort(said)
	if !strings.Contains(said[0], demoPostOne) || !strings.Contains(said[1], demoPostTwo) {
		d.t.Errorf("drafts posted = %q, want one for each post", said)
	}

	// Each filed a card with its draft, for the team that owns the task.
	cards := d.pendingCards()
	if len(cards) != 2 {
		d.t.Fatalf("pending cards = %d, want one draft card per run", len(cards))
	}
	jobs := map[string]bool{}
	for _, r := range d.runs() {
		jobs[r.JobID.String()] = true
	}
	for _, c := range cards {
		if !slices.Equal(c.Roles, []string{roleMarketing}) {
			d.t.Errorf("card %q scopes = %v, want the task's role", c.Title, c.Roles)
		}
		if c.JobID == nil || !jobs[c.JobID.String()] {
			d.t.Errorf("card %q is not tied to one of the runs", c.Title)
		}
		delete(jobs, c.JobID.String())
	}

	// Eyes while it was being worked, a check mark once both were done.
	log := d.slackAPI.reactionLog(demoChannel, demoAskedTS)
	if len(log) == 0 || log[0] != "+eyes" {
		d.t.Fatalf("reactions = %v, want eyes first", log)
	}
	if done := slices.Index(log, "+white_check_mark"); done < 1 {
		d.t.Errorf("reactions = %v, want a check mark after the eyes", log)
	}
	if slices.Contains(log, "+warning") {
		d.t.Errorf("reactions = %v: nothing was blocked", log)
	}
	if on := d.slackAPI.reactionsOn(demoChannel, demoAskedTS); len(on) != 1 || !on["white_check_mark"] {
		d.t.Errorf("reactions left on the message = %v, want only the check mark", on)
	}
}

// "Copywriter, ..." goes straight to the Copywriter: Kit's loop is not
// asked who should do it or given anything to do but hand it off.
func TestDemo_MessageNamingTheAgentBecomesTwoParallelPersonaRuns(t *testing.T) {
	d := newDemo(t)
	d.ask("Copywriter, two Instagram posts for Friday's trivia")

	kit := d.kitCalls()
	if len(kit) != 1 {
		t.Fatalf("model calls by Kit's loop = %d, want 1: one call to split the request, then stop", len(kit))
	}
	if kit[0].Model != anthropic.ModelHaiku() {
		t.Errorf("split ran on %s, want the small model", kit[0].Model)
	}
	if got := offered(kit[0]); !slices.Equal(got, []string{toolHandoff, toolReplyInThread}) {
		t.Errorf("tools offered for a named message = %v, want only handoff and the reply", got)
	}
	shown := requestText(t, kit[0])
	if !strings.Contains(shown, "This message is for Copywriter") {
		t.Error("the split should be told who the message is for")
	}
	// It has neither memory tool, so it is not told how to take a
	// standing instruction with them.
	if strings.Contains(shown, standingInstructionGuidance) {
		t.Error("the split was given the guidance that tells it to call save_memory, which it doesn't have")
	}
	if strings.Contains(shown, "Copywriter, two Instagram") {
		t.Error("the agent's name should be taken off the front of the request")
	}
	if left := d.slackAPI.standing(); len(left) != 0 {
		t.Errorf("Kit left %d message(s) of its own; the agent answers for itself: %+v", len(left), left)
	}

	tasks := d.assertHandedOff()
	d.runDue()
	d.assertWorked(tasks)
}

// Without the name, Kit's own loop decides the Copywriter is who to ask
// and uses the handoff tool, whose description told it who it could use.
func TestDemo_UnnamedRequestIsHandedOffByKitsLoop(t *testing.T) {
	d := newDemo(t)
	d.ask("can we get two Instagram posts for Friday's trivia?")

	kit := d.kitCalls()
	if len(kit) != 2 {
		t.Fatalf("model calls by Kit's loop = %d, want 2 (hand off, then tell the asker)", len(kit))
	}
	var handoff *anthropic.Tool
	for i, tl := range kit[0].Tools {
		if tl.Name == toolHandoff {
			handoff = &kit[0].Tools[i]
		}
	}
	if handoff == nil {
		t.Fatalf("Kit's loop was not offered handoff; offered %v", offered(kit[0]))
	}
	if !strings.Contains(handoff.Description, "- Copywriter: Write promo copy for events.") {
		t.Errorf("handoff description should list the agents Maya can use, got: %s", handoff.Description)
	}
	assertHandoffFidelity(t, "Kit's loop", handoff.Description)
	if !strings.Contains(requestText(t, kit[0]), standingInstructionGuidance) {
		t.Error("Kit's full loop, which can save memories, should still be told how to take a standing instruction")
	}
	overMCP := false
	for _, tool := range instance.RegisterMCPTools(d.pool, nil) {
		if tool.Tool.Name == toolHandoff {
			overMCP = true
			assertHandoffFidelity(t, "MCP", tool.Tool.Description)
		}
	}
	if !overMCP {
		t.Error("handoff is not offered over MCP")
	}
	plain := 0
	for _, p := range d.slackAPI.posts() {
		if p.str("text") == "Copywriter is on it." {
			plain++
			if p.str("username") != "" {
				t.Errorf("Kit's own reply went out as %q", p.str("username"))
			}
		}
	}
	if plain != 1 {
		t.Errorf("Kit's acknowledgement posted %d times, want 1", plain)
	}

	tasks := d.assertHandedOff()
	d.runDue()
	d.assertWorked(tasks)
}

// assertHandoffFidelity checks a handoff description tells whoever writes
// the tasks to pass the request on as it was given. From the live run:
// Kit's loop added "use only confirmed facts, leave placeholders" and
// resolved "Saturday" to a date, and the drafts came back as shells.
func assertHandoffFidelity(t *testing.T, surface, description string) {
	t.Helper()
	for _, want := range []string{
		"Copy the person's specifics across",
		"Don't add requirements, cautions or conditions they didn't state",
		"Quote an ambiguous date in their words",
	} {
		if !strings.Contains(description, want) {
			t.Errorf("%s: the handoff description is missing %q:\n%s", surface, want, description)
		}
	}
}

// standingInstructionGuidance is a phrase from the guidance on taking a
// standing instruction (internal/agent/prompts/system_standing_instructions.tmpl),
// which ends by telling the model to call save_memory and search_memories.
const standingInstructionGuidance = "telling you how things should go from here on"
