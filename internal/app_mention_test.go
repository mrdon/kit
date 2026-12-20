package internal

import (
	"encoding/json"
	"testing"
)

// "@Kit here's the PDF" arrives as an app_mention with subtype file_share;
// it must reach the agent with its file, not be dropped as "a subtype".
func TestParseMentionEvent_FileShareAndBroadcastAreProcessed(t *testing.T) {
	evt, ok := parseMentionEvent(json.RawMessage(`{"type":"app_mention","subtype":"file_share","user":"U1","text":"<@UKIT> here's the PDF","ts":"10.1","channel":"C1","files":[{"id":"F1","name":"menu.pdf","url_private_download":"https://files.example/menu.pdf"}]}`))
	if !ok {
		t.Fatal("a mention carrying an upload was dropped")
	}
	if len(evt.Files) != 1 || evt.Files[0].Name != "menu.pdf" {
		t.Errorf("files = %+v, want the upload", evt.Files)
	}
	evt, ok = parseMentionEvent(json.RawMessage(`{"type":"app_mention","subtype":"thread_broadcast","user":"U1","text":"<@UKIT> and this","ts":"10.2","thread_ts":"10.1","channel":"C1"}`))
	if !ok {
		t.Fatal("a mention also sent to the channel was dropped")
	}
	if evt.ThreadTS != "10.1" {
		t.Errorf("thread = %q, want the parent's", evt.ThreadTS)
	}
}

// An edit re-delivers the mention and is dropped. Another app's post is
// not: a Workflow Builder step that posts "@Kit ..." is a request, as it
// was before the filter existed. Kit's own posts never get this far (the
// Slack handler drops them; see slack/handler_test.go).
func TestParseMentionEvent_EditsAreDroppedAndOtherAppsAreNot(t *testing.T) {
	if _, ok := parseMentionEvent(json.RawMessage(
		`{"type":"app_mention","subtype":"message_changed","user":"U1","text":"<@UKIT> hi","ts":"10.1","channel":"C1"}`)); ok {
		t.Error("an edited mention was processed")
	}
	for _, raw := range []string{
		`{"type":"app_mention","bot_id":"B1","user":"UBOT","text":"<@UKIT> hi","ts":"10.1","channel":"C1"}`,
		`{"type":"app_mention","subtype":"bot_message","bot_id":"B1","text":"<@UKIT> hi","ts":"10.1","channel":"C1"}`,
	} {
		if _, ok := parseMentionEvent(json.RawMessage(raw)); !ok {
			t.Errorf("dropped another app's mention: %s", raw)
		}
	}
}
