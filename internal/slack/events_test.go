package slack

import (
	"encoding/json"
	"testing"
)

// A mention is dropped only for an explicit reason. Another app's post
// that mentions Kit (a Workflow Builder step) is a request like any other;
// Kit's own posts are dropped by the handler (handler_test.go). A subtype Kit has no
// rule for (an upload, a reply also sent to the channel) is a person
// asking, and dropping it silently stops file ingestion from Slack.
func TestAppMentionDropReason(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		process bool
	}{
		{"plain mention", `{"type":"app_mention","user":"U1","text":"<@UKIT> hi","ts":"1.1","channel":"C1"}`, true},
		{"mention with an upload", `{"type":"app_mention","subtype":"file_share","user":"U1","text":"<@UKIT> here's the PDF","ts":"1.1","channel":"C1","files":[{"id":"F1","name":"a.pdf"}]}`, true},
		{"reply also sent to channel", `{"type":"app_mention","subtype":"thread_broadcast","user":"U1","text":"<@UKIT> hi","ts":"1.2","thread_ts":"1.1","channel":"C1"}`, true},
		{"unknown subtype", `{"type":"app_mention","subtype":"something_new","user":"U1","text":"<@UKIT> hi","ts":"1.1","channel":"C1"}`, true},
		{"another app's post", `{"type":"app_mention","bot_id":"B1","user":"UBOT","text":"<@UKIT> hi","ts":"1.1","channel":"C1"}`, true},
		{"another app's post, bot_message subtype", `{"type":"app_mention","subtype":"bot_message","bot_id":"B1","text":"<@UKIT> hi","ts":"1.1","channel":"C1"}`, true},
		{"edit", `{"type":"app_mention","subtype":"message_changed","user":"U1","text":"<@UKIT> hi","ts":"1.1","channel":"C1"}`, false},
		{"delete", `{"type":"app_mention","subtype":"message_deleted","user":"U1","ts":"1.1","channel":"C1"}`, false},
		{"no user", `{"type":"app_mention","text":"<@UKIT> hi","ts":"1.1","channel":"C1"}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var m AppMentionEvent
			if err := json.Unmarshal([]byte(tc.payload), &m); err != nil {
				t.Fatal(err)
			}
			reason := m.DropReason()
			if got := reason == ""; got != tc.process {
				t.Errorf("processed = %v (reason %q), want %v", got, reason, tc.process)
			}
			if m.ShouldProcess() != tc.process {
				t.Errorf("ShouldProcess = %v, want %v", m.ShouldProcess(), tc.process)
			}
		})
	}
}
