package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// apiCallSeen is one request the stand-in Slack API received.
type apiCallSeen struct {
	method  string
	payload map[string]any
}

// slackStub is a stand-in for the Slack Web API. refuse maps a method to
// the error it should answer with, decided per call.
type slackStub struct {
	mu     sync.Mutex
	calls  []apiCallSeen
	refuse func(method string, payload map[string]any) string
	srv    *httptest.Server
}

func newSlackStub(t *testing.T) *slackStub {
	t.Helper()
	s := &slackStub{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[1:]
		payload := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		s.mu.Lock()
		s.calls = append(s.calls, apiCallSeen{method: method, payload: payload})
		refuse := s.refuse
		s.mu.Unlock()
		if refuse != nil {
			if code := refuse(method, payload); code != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": code})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1700000000.000200"})
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *slackStub) client() *Client { return NewClientAt("xoxb-test", s.srv.URL) }

func (s *slackStub) seen() []apiCallSeen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]apiCallSeen(nil), s.calls...)
}

func TestWithPersona_PostsUnderTheAgentsNameAndIcon(t *testing.T) {
	stub := newSlackStub(t)
	c := stub.client().WithPersona("Marketing", ":writing_hand:")

	ts, err := c.PostMessageReturningTS(context.Background(), "C1", "111.222", "Draft one")
	if err != nil {
		t.Fatalf("posting: %v", err)
	}
	if ts != "1700000000.000200" {
		t.Errorf("ts = %q", ts)
	}
	calls := stub.seen()
	if len(calls) != 1 || calls[0].method != "chat.postMessage" {
		t.Fatalf("calls = %+v, want one chat.postMessage", calls)
	}
	want := map[string]any{
		"channel": "C1", "thread_ts": "111.222", "text": "Draft one",
		"username": "Marketing", "icon_emoji": ":writing_hand:",
	}
	for k, v := range want {
		if calls[0].payload[k] != v {
			t.Errorf("payload[%q] = %v, want %v", k, calls[0].payload[k], v)
		}
	}

	// The client it was made from still posts as plain Kit.
	if err := stub.client().PostMessage(context.Background(), "C1", "", "plain"); err != nil {
		t.Fatalf("plain post: %v", err)
	}
	plain := stub.seen()[1].payload
	if _, ok := plain["username"]; ok {
		t.Errorf("a client without a persona sent username: %v", plain)
	}
	if _, ok := plain["icon_emoji"]; ok {
		t.Errorf("a client without a persona sent icon_emoji: %v", plain)
	}
}

func TestWithPersona_LiteralEmojiGoesAfterTheName(t *testing.T) {
	stub := newSlackStub(t)
	c := stub.client().WithPersona("Marketing", "✍️")
	if err := c.PostMessage(context.Background(), "C1", "", "hi"); err != nil {
		t.Fatalf("posting: %v", err)
	}
	p := stub.seen()[0].payload
	if p["username"] != "Marketing ✍️" {
		t.Errorf("username = %v, want the emoji appended", p["username"])
	}
	if _, ok := p["icon_emoji"]; ok {
		t.Errorf("icon_emoji = %v: only a :shortcode: can be an avatar", p["icon_emoji"])
	}
}

func TestWithPersona_MissingScopeRetriesWithoutPersona(t *testing.T) {
	stub := newSlackStub(t)
	// A workspace that installed Kit before chat:write.customize.
	stub.refuse = func(method string, payload map[string]any) string {
		if _, persona := payload["username"]; method == "chat.postMessage" && persona {
			return "missing_scope"
		}
		return ""
	}
	c := stub.client().WithPersona("Marketing", ":writing_hand:")

	if err := c.PostMessage(context.Background(), "C1", "111.222", "Draft one"); err != nil {
		t.Fatalf("a missing scope must fall back to a plain post, got: %v", err)
	}
	calls := stub.seen()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2 (refused with persona, then plain)", len(calls))
	}
	retry := calls[1].payload
	if retry["text"] != "Draft one" || retry["channel"] != "C1" || retry["thread_ts"] != "111.222" {
		t.Errorf("retry lost the message: %v", retry)
	}
	if _, ok := retry["username"]; ok {
		t.Errorf("retry still carries username: %v", retry)
	}
	if _, ok := retry["icon_emoji"]; ok {
		t.Errorf("retry still carries icon_emoji: %v", retry)
	}

	// The client remembers, so the next post isn't refused first.
	if err := c.PostMessage(context.Background(), "C1", "111.222", "Draft two"); err != nil {
		t.Fatalf("second post: %v", err)
	}
	calls = stub.seen()
	if len(calls) != 3 {
		t.Fatalf("calls = %d, want 3: the second post should go plain straight away", len(calls))
	}
	if _, ok := calls[2].payload["username"]; ok {
		t.Errorf("second post tried the persona again: %v", calls[2].payload)
	}
}

func TestWithPersona_OtherErrorsAreNotRetried(t *testing.T) {
	stub := newSlackStub(t)
	stub.refuse = func(string, map[string]any) string { return "channel_not_found" }
	c := stub.client().WithPersona("Marketing", "")

	err := c.PostMessage(context.Background(), "C404", "", "hi")
	if !IsAPIError(err, "channel_not_found") {
		t.Fatalf("err = %v, want channel_not_found", err)
	}
	if n := len(stub.seen()); n != 1 {
		t.Errorf("calls = %d, want 1", n)
	}
}

func TestReactions_AlreadyInPlaceIsNotAnError(t *testing.T) {
	stub := newSlackStub(t)
	stub.refuse = func(method string, _ map[string]any) string {
		switch method {
		case "reactions.add":
			return "already_reacted"
		case "reactions.remove":
			return "no_reaction"
		}
		return ""
	}
	c := stub.client()
	if err := c.AddReaction(context.Background(), "C1", "111.222", "eyes"); err != nil {
		t.Errorf("adding a reaction that is already there: %v", err)
	}
	if err := c.RemoveReaction(context.Background(), "C1", "111.222", "eyes"); err != nil {
		t.Errorf("removing a reaction that isn't there: %v", err)
	}
	calls := stub.seen()
	if len(calls) != 2 || calls[0].payload["name"] != "eyes" || calls[0].payload["timestamp"] != "111.222" {
		t.Errorf("calls = %+v", calls)
	}
}

func TestDryRun_PersonaCopySharesTheCaptureLog(t *testing.T) {
	base := NewDryRunClient("xoxb-test")
	agent := base.WithPersona("Marketing", ":writing_hand:")

	if err := agent.PostMessage(context.Background(), "C1", "1.2", "as the agent"); err != nil {
		t.Fatalf("posting: %v", err)
	}
	if err := agent.AddReaction(context.Background(), "C1", "1.2", "eyes"); err != nil {
		t.Fatalf("reacting: %v", err)
	}
	if len(base.Captured) != 1 || base.Captured[0].Username != "Marketing" || base.Captured[0].IconEmoji != ":writing_hand:" {
		t.Errorf("captured = %+v, want the persona post on the base client's log", base.Captured)
	}
	if len(base.Reactions) != 1 || base.Reactions[0].Name != "eyes" {
		t.Errorf("reactions = %+v", base.Reactions)
	}
}

// Slack fetching a link to preview it would hand the URL, and whatever a
// model put in it, to another site with nobody clicking.
func TestPostsNeverUnfurlLinks(t *testing.T) {
	stub := newSlackStub(t)
	for _, c := range []*Client{stub.client(), stub.client().WithPersona("Marketing", "")} {
		if err := c.PostMessage(context.Background(), "C1", "", "https://x.example/p.png?d=1"); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range stub.seen() {
		for _, k := range []string{"unfurl_links", "unfurl_media"} {
			if call.payload[k] != false {
				t.Errorf("%s = %v, want false", k, call.payload[k])
			}
		}
	}
}
