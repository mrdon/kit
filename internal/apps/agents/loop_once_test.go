package agents

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
)

// inUserTurns counts how many times needle appears in the text of the
// user messages of one request to the model.
func inUserTurns(t *testing.T, req anthropic.Request, needle string) int {
	t.Helper()
	n := 0
	for _, m := range req.Messages {
		if m.Role != "user" {
			continue
		}
		for _, c := range m.Content {
			if c.Type == "text" {
				n += strings.Count(c.Text, needle)
			}
		}
	}
	return n
}

// wantOnce fails unless each needle is in the request's user turns
// exactly once.
func wantOnce(t *testing.T, what string, req anthropic.Request, needles ...string) {
	t.Helper()
	for _, needle := range needles {
		if n := inUserTurns(t, req, needle); n != 1 {
			raw, _ := json.Marshal(req.Messages)
			t.Errorf("%s: %q is in the request's user turns %d times, want once\n%s", what, needle, n, raw)
		}
	}
}

// Every turn of the loop sends its message to the model once. It used to
// be sent twice: stored as an event, rebuilt from the events, and then
// appended again as the live message.

func TestLoop_SlackChatSendsEachMessageOnce(t *testing.T) {
	w := newWorld(t)
	w.useFakeSlack()
	mention := func(ts, thread, text string) {
		ev := map[string]string{
			"type": "app_mention", "user": w.slackID(w.maya.UserID), "channel": "C0ONCE",
			"ts": ts, "text": "<@U0KIT> " + text,
		}
		if thread != "" {
			ev["thread_ts"] = thread
		}
		w.llm.script(callTool(toolReplyInThread, map[string]any{"text": "ok"}))
		w.slackApp().HandleSlackEvent(w.tenant.SlackTeamID, slackEventJSON(t, ev), "app_mention")
	}
	mention("1700003000.000001", "", "FIRSTMARK please")
	calls := w.llm.calls()
	if len(calls) == 0 {
		t.Fatal("the first message never reached the model")
	}
	wantOnce(t, "first turn", calls[0], "FIRSTMARK")

	before := len(calls)
	mention("1700003000.000002", "1700003000.000001", "SECONDMARK too")
	calls = w.llm.calls()
	if len(calls) == before {
		t.Fatal("the follow-up never reached the model")
	}
	wantOnce(t, "follow-up turn", calls[before], "FIRSTMARK", "SECONDMARK")
}

func TestLoop_AJobSendsItsPromptOnce(t *testing.T) {
	w := newWorld(t)
	// The scheduler builds its own Slack client from the stored token:
	// nothing here may leave this machine.
	llmkeystest.RefuseOutsideCalls(t)
	w.withKeys()
	token, err := instance.enc.Encrypt("xoxb-fake-not-a-token")
	if err != nil {
		t.Fatalf("encrypting bot token: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE tenants SET bot_token = $2 WHERE id = $1`, w.tenant.ID, token); err != nil {
		t.Fatalf("setting bot token: %v", err)
	}
	job, err := models.CreateJob(w.ctx, w.pool, w.tenant.ID, w.maya.UserID, "Report on JOBMARK.", "0 9 * * *", "UTC",
		"", "", nil, false, nil, nil, nil)
	if err != nil {
		t.Fatalf("creating job: %v", err)
	}
	for round := 1; round <= 2; round++ {
		before := len(w.llm.calls())
		w.llm.script(say("done"))
		w.makeDue(job.ID, time.Hour)
		w.runDue()
		calls := w.llm.calls()
		if len(calls) == before {
			j := w.job(job.ID)
			t.Fatalf("round %d: the job never reached the model: status=%s err=%v", round, j.Status, j.LastError)
		}
		// A second fire that shares the first one's session carries the
		// first prompt once more, as history; never more than that.
		if n := inUserTurns(t, calls[before], "JOBMARK"); n < 1 || n > round {
			raw, _ := json.Marshal(calls[before].Messages)
			t.Errorf("fire %d: the job's prompt is in the request %d times\n%s", round, n, raw)
		}
	}
}

func TestLoop_AnAgentRunSendsEachMessageOnce(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Poster", "post_to_channel")
	w.assign("Announce RUNMARK night", a.UserID)
	w.llm.script(callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Trivia Thursday"}))
	w.runDue()
	calls := w.llm.calls()
	if len(calls) != 1 {
		t.Fatalf("model calls on the first turn = %d, want 1", len(calls))
	}
	wantOnce(t, "first turn", calls[0], "Task: Announce RUNMARK night")

	// Resume: the approval brings the run back in the same session.
	if _, err := cards.ServiceForGating().ResolveDecision(w.ctx, w.maya, w.pendingCards()[0].ID, "approve", nil); err != nil {
		t.Fatalf("approving: %v", err)
	}
	w.llm.script(finishOnly("Posted."))
	w.runDue()
	calls = w.llm.calls()
	if len(calls) != 2 {
		t.Fatalf("model calls after the resume = %d, want 2", len(calls))
	}
	wantOnce(t, "resume", calls[1], "Task: Announce RUNMARK night")
	texts := map[string]int{}
	for _, m := range calls[1].Messages {
		for _, c := range m.Content {
			if m.Role == "user" && c.Type == "text" {
				texts[c.Text[strings.Index(c.Text, "\n")+1:]]++
			}
		}
	}
	for text, n := range texts {
		if n > 1 {
			t.Errorf("resume: a user message is in the request %d times: %.80q", n, text)
		}
	}

	// A run on a task a schedule trigger opened.
	b := w.bindSchedule(a.Name, `{"cron":"0 8 2 * *","title":"Write the CRONMARK report {date}"}`)
	w.llm.script(finishOnly("ok"))
	w.fireAt(b, lastFire(t, w))
	w.drain()
	calls = w.llm.calls()
	wantOnce(t, "schedule trigger run", calls[len(calls)-1], "Task: Write the CRONMARK report")
}
