package slack

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

const testSigningSecret = "shh"

// deliver posts a signed event_callback to the handler and returns the
// inner events handed on for processing.
func deliver(t *testing.T, envelope string) []string {
	t.Helper()
	got := make(chan string, 1)
	h := NewHandler(testSigningSecret, func(_ string, event json.RawMessage, _ string) { got <- string(event) })
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(testSigningSecret))
	fmt.Fprintf(mac, "v0:%s:%s", ts, envelope)
	req := httptest.NewRequest(http.MethodPost, "/slack/events", bytes.NewBufferString(envelope))
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	select {
	case ev := <-got:
		return []string{ev}
	case <-time.After(200 * time.Millisecond):
		return nil
	}
}

func envelope(event string) string {
	return `{"type":"event_callback","team_id":"T1","api_app_id":"AKIT",` +
		`"authorizations":[{"user_id":"UKIT","is_bot":true}],"event":` + event + `}`
}

// Another app's post that mentions Kit is processed, as it always was: a
// Workflow Builder step that posts "@Kit ..." is how some teams ask.
func TestHandler_AnotherAppsMentionIsProcessed(t *testing.T) {
	for name, event := range map[string]string{
		"with a user":          `{"type":"app_mention","bot_id":"BFLOW","app_id":"AFLOW","user":"UFLOW","text":"<@UKIT> morning report","ts":"1.1","channel":"C1"}`,
		"bot_message, no user": `{"type":"app_mention","subtype":"bot_message","bot_id":"BFLOW","bot_profile":{"app_id":"AFLOW"},"text":"<@UKIT> morning report","ts":"1.1","channel":"C1"}`,
		"a person":             `{"type":"app_mention","user":"U1","text":"<@UKIT> hi","ts":"1.1","channel":"C1"}`,
	} {
		if got := deliver(t, envelope(event)); len(got) != 1 {
			t.Errorf("%s: handed on %d events, want 1", name, len(got))
		}
	}
}

// Kit's own post, under an agent's persona or not, can mention Kit. It
// must not come back in as a request: that is Kit talking to itself.
func TestHandler_KitsOwnMentionIsDropped(t *testing.T) {
	for name, event := range map[string]string{
		"persona post, by app id":      `{"type":"app_mention","subtype":"bot_message","bot_id":"BKIT","app_id":"AKIT","username":"Copywriter","text":"<@UKIT> draft is ready","ts":"1.1","channel":"C1"}`,
		"persona post, by bot profile": `{"type":"app_mention","bot_id":"BKIT","bot_profile":{"app_id":"AKIT"},"username":"Copywriter","text":"<@UKIT> draft is ready","ts":"1.1","channel":"C1"}`,
		"Kit's bot user":               `{"type":"app_mention","bot_id":"BKIT","user":"UKIT","text":"<@UKIT> hello me","ts":"1.1","channel":"C1"}`,
		// A bot post that does not say which app it is could be Kit's own.
		"bot post with no app id":    `{"type":"app_mention","bot_id":"BWHO","username":"Copywriter","text":"<@UKIT> draft is ready","ts":"1.1","channel":"C1"}`,
		"bot_message with no app id": `{"type":"app_mention","subtype":"bot_message","bot_id":"BWHO","user":"UOTHER","text":"<@UKIT> hi","ts":"1.1","channel":"C1"}`,
	} {
		if got := deliver(t, envelope(event)); len(got) != 0 {
			t.Errorf("%s: handed on %d events, want none", name, len(got))
		}
	}
}
