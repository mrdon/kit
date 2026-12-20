package agents

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/email/emailtest"
	"github.com/mrdon/kit/internal/apps/task"
)

// shownMail reports which of BATCH-1..n a request put before the model.
func shownMail(t *testing.T, req anthropic.Request, n int) []int {
	t.Helper()
	text := requestText(t, req)
	var out []int
	for i := 1; i <= n; i++ {
		if strings.Contains(text, fmt.Sprintf("BATCH-%02d-END", i)) {
			out = append(out, i)
		}
	}
	return out
}

// behave makes the scripted model act one way for every triage run until
// told otherwise.
type behave struct{ mode string }

func (m *mailWorld) behave() *behave {
	b := &behave{mode: "finish"}
	m.llm.route = func(req anthropic.Request) (anthropic.Response, bool) {
		if strings.Contains(requestText(m.t, req), "You have used all") {
			return say("Out of turns."), true
		}
		switch b.mode {
		case "loop":
			return callTool("search_memories", map[string]any{"query": "bills"}), true
		case "quit":
			return say("I will stop here."), true
		}
		return finishOnly("read"), true
	}
	return b
}

// firstCallOfLastRun is the request that opened the newest run that
// reached the model after the given number of calls.
func (m *mailWorld) firstCallAfter(before int) anthropic.Request {
	m.t.Helper()
	calls := m.llm.calls()
	if len(calls) <= before {
		m.t.Fatalf("no model call after the first %d", before)
	}
	return calls[before]
}

// Three runs that die on the model API used to count as three failures
// of the batch, after which up to forty messages were passed over with a
// log line. A run that never had a fair try now counts for nothing: the
// same mail is read again until a run can work.
func TestTriage_AnAPIFailureNeverPassesMailOver(t *testing.T) {
	m := newMailWorld(t)
	box := m.mailbox(m.maya, "maya@gravity.test")
	m.on()
	m.triage()
	for i := 1; i <= 3; i++ {
		box.Deliver(emailtest.Mail{From: "dana@acme.test", Subject: fmt.Sprintf("BATCH-%02d-END", i), Text: "please confirm"})
	}
	m.behave()
	m.llm.refuse = func(anthropic.Request) (int, string) { return 401, "" }
	for range 5 {
		m.triage()
	}
	runs := m.runsAbout(m.maya)
	failed := 0
	for _, r := range runs {
		if r.Status == StatusFailed {
			failed++
		}
	}
	if failed != 5 {
		t.Fatalf("setup: %d of the runs failed on the API, want 5: %+v", failed, runs)
	}
	m.llm.refuse = nil
	before := len(m.llm.calls())
	m.triage()
	if got := shownMail(t, m.firstCallAfter(before), 3); len(got) != 3 {
		t.Fatalf("after five API failures the next run was shown messages %v, want all three", got)
	}
	runs = m.runsAbout(m.maya)
	if last := runs[len(runs)-1]; last.Status != StatusCompleted {
		t.Fatalf("the run after the API came back: %s %q", last.Status, last.Error)
	}
	for _, c := range m.briefings() {
		if strings.Contains(c.Title, "not triaged") || strings.Contains(c.Title, "skipped") {
			t.Errorf("a message was reported as passed over: %q", c.Title)
		}
	}
}

// A batch the agent cannot get through is halved and tried again, down
// to one message. Only a single message that fails three times on its
// own is passed over, and then its owner is told which one and the
// admins that one was.
func TestTriage_ABatchThatCannotBeFinishedIsHalvedThenOneMessageIsSkipped(t *testing.T) {
	m := newMailWorld(t)
	box := m.mailbox(m.maya, "maya@gravity.test")
	m.on()
	m.triage()
	const total = 5
	for i := 1; i <= total; i++ {
		box.Deliver(emailtest.Mail{From: "Dana Sender <dana@acme.test>", Subject: fmt.Sprintf("BATCH-%02d-END", i), Text: "please confirm"})
	}
	b := m.behave()
	fire := func(mode string) []int {
		t.Helper()
		b.mode = mode
		before := len(m.llm.calls())
		m.triage()
		return shownMail(t, m.firstCallAfter(before), total)
	}
	same := func(got []int, want ...int) bool { return fmt.Sprint(got) == fmt.Sprint(want) }

	// Out of turns: halve at once. 5 -> 2 -> 1.
	if got := fire("loop"); !same(got, 1, 2, 3, 4, 5) {
		t.Fatalf("first batch = %v", got)
	}
	runs := m.runsAbout(m.maya)
	if last := runs[len(runs)-1]; last.Status != StatusStoppedLimit {
		t.Fatalf("setup: the looping run ended %s, want stopped_limit", last.Status)
	}
	if got := fire("loop"); !same(got, 1, 2) {
		t.Fatalf("after running out of turns on 5 the next batch = %v, want the first 2", got)
	}
	// One message, alone, that the model walks away from three times.
	for try := 1; try <= 3; try++ {
		if got := fire("quit"); !same(got, 1) {
			t.Fatalf("try %d on the single message was shown %v", try, got)
		}
	}
	var mine, admins *briefingCard
	for i, c := range m.briefings() {
		switch {
		case strings.Contains(c.Title, "not triaged"):
			mine = &m.briefings()[i]
		case strings.Contains(c.Title, "skipped 1 email"):
			admins = &m.briefings()[i]
		}
	}
	if mine == nil || !strings.Contains(mine.Body, "BATCH-01-END") || !strings.Contains(mine.Body, "dana@acme.test") || len(mine.Roles) != 0 {
		t.Fatalf("the person should be told which message was skipped, on a card for them alone: %+v", mine)
	}
	if admins == nil || strings.Contains(admins.Body, "BATCH-") || strings.Contains(admins.Body, "dana@") ||
		len(admins.Roles) != 1 || admins.Roles[0] != "admin" {
		t.Fatalf("admins should be told one was skipped and nothing of what it said: %+v", admins)
	}
	// The mailbox moves on to the mail after it, a little at a time.
	if got := fire("finish"); !same(got, 2) {
		t.Fatalf("after the skip the next batch = %v, want message 2 alone", got)
	}
	if got := fire("finish"); !same(got, 3, 4) {
		t.Fatalf("after one finished batch the next = %v, want it doubled to 3 and 4", got)
	}
	if got := fire("finish"); !same(got, 5) {
		t.Fatalf("the last batch = %v", got)
	}
}

// A second quit on a batch of several halves it; the first does not.
func TestTriage_TwoUnfinishedRunsHalveABatch(t *testing.T) {
	m := newMailWorld(t)
	box := m.mailbox(m.maya, "maya@gravity.test")
	m.on()
	m.triage()
	for i := 1; i <= 4; i++ {
		box.Deliver(emailtest.Mail{From: "dana@acme.test", Subject: fmt.Sprintf("BATCH-%02d-END", i), Text: "x"})
	}
	b := m.behave()
	b.mode = "quit"
	var sizes []int
	for range 3 {
		before := len(m.llm.calls())
		m.triage()
		sizes = append(sizes, len(shownMail(t, m.firstCallAfter(before), 4)))
	}
	if fmt.Sprint(sizes) != "[4 4 2]" {
		t.Fatalf("batch sizes over three unfinished runs = %v, want [4 4 2]", sizes)
	}
}

// The built-in is sized so a full batch fits in one run, and has no tool
// it cannot use.
func TestTriage_TheBuiltinFitsAFullBatchAndHasNoAttachmentTool(t *testing.T) {
	m := newMailWorld(t)
	d, err := m.svc.Get(m.ctx, m.admin, triageName)
	if err != nil {
		t.Fatal(err)
	}
	if d.MaxTurnsPerRun < 3*10+5 {
		t.Errorf("max_turns_per_run = %d: a batch of 10 needs about three turns a message", d.MaxTurnsPerRun)
	}
	for _, tool := range d.Granted {
		if tool == "read_attachment" {
			t.Error("Inbox Triage is granted read_attachment, which cannot read mail attachments")
		}
	}
	out := m.mustMCP(m.admin, toolAddBuiltin, map[string]any{"kind": task.BuiltinInboxTriage, "name": "Second Triage"})
	if !strings.Contains(out, "1,16,31,46 * * * *") || strings.Contains(out, "6,21,36,51") {
		t.Errorf("the suggested schedule should keep clear of the built-in intake's own minutes: %s", out)
	}
}
