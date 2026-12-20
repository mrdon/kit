package agents

// A stand-in for the Slack Web API, for tests that need to see what went
// over the wire: the persona fields on a post, and reactions in order.
// The dry-run client in the harness is enough for everything else.

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal"
	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
)

// slackCall is one request the stand-in received.
type slackCall struct {
	method  string
	payload map[string]any
	// ts is the timestamp the stand-in answered with: for a post, the
	// new message's.
	ts string
}

func (c slackCall) str(key string) string {
	s, _ := c.payload[key].(string)
	return s
}

type fakeSlack struct {
	mu    sync.Mutex
	calls []slackCall
	srv   *httptest.Server
	// refuse, when set, returns the Slack error code to answer a call
	// with, or "" to accept it.
	refuse func(c slackCall) string
	// people overrides what users.info says about a Slack user id; anyone
	// not listed is an ordinary full member.
	people map[string]map[string]any
	// settle, when set, waits for Slack work done off the request path
	// before the log is read.
	settle func()
	// hold, when set, is read from before a reaction call is answered: a
	// slow Slack.
	hold chan struct{}
}

func newFakeSlack(t *testing.T) *fakeSlack {
	t.Helper()
	f := &fakeSlack{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlack) serve(w http.ResponseWriter, r *http.Request) {
	call := slackCall{method: r.URL.Path[1:], payload: map[string]any{}}
	body, _ := io.ReadAll(r.Body)
	if json.Unmarshal(body, &call.payload) != nil {
		form, _ := url.ParseQuery(string(body))
		for k := range form {
			call.payload[k] = form.Get(k)
		}
	}
	f.mu.Lock()
	call.ts = fmt.Sprintf("1700009999.%06d", len(f.calls)+1)
	f.calls = append(f.calls, call)
	refuse, hold := f.refuse, f.hold
	f.mu.Unlock()
	if hold != nil && strings.HasPrefix(call.method, "reactions.") {
		<-hold
	}

	w.Header().Set("Content-Type", "application/json")
	if refuse != nil {
		if code := refuse(call); code != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": code})
			return
		}
	}
	resp := map[string]any{"ok": true, "ts": call.ts, "channel": call.str("channel")}
	if call.method == "users.info" {
		user := map[string]any{"id": call.str("user")}
		f.mu.Lock()
		maps.Copy(user, f.people[call.str("user")])
		f.mu.Unlock()
		resp["user"] = user
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *fakeSlack) all() []slackCall {
	if f.settle != nil {
		f.settle()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]slackCall(nil), f.calls...)
}

// posts returns the chat.postMessage calls, in order.
func (f *fakeSlack) posts() []slackCall {
	var out []slackCall
	for _, c := range f.all() {
		if c.method == "chat.postMessage" {
			out = append(out, c)
		}
	}
	return out
}

// standing returns the posts still up: Kit's own loop posts a "Thinking..."
// placeholder and deletes it, which is not a message anyone is left with.
func (f *fakeSlack) standing() []slackCall {
	deleted := map[string]bool{}
	for _, c := range f.all() {
		if c.method == "chat.delete" {
			deleted[c.str("ts")] = true
		}
	}
	var out []slackCall
	for _, c := range f.posts() {
		if !deleted[c.ts] {
			out = append(out, c)
		}
	}
	return out
}

// postsAs returns the posts sent under a persona name.
func (f *fakeSlack) postsAs(username string) []slackCall {
	var out []slackCall
	for _, c := range f.posts() {
		if c.str("username") == username {
			out = append(out, c)
		}
	}
	return out
}

// reactionLog returns what happened to the reactions on one message, in
// order: "+eyes" for an add, "-eyes" for a remove.
func (f *fakeSlack) reactionLog(channel, ts string) []string {
	var out []string
	for _, c := range f.all() {
		if c.str("channel") != channel || c.str("timestamp") != ts {
			continue
		}
		switch c.method {
		case "reactions.add":
			out = append(out, "+"+c.str("name"))
		case "reactions.remove":
			out = append(out, "-"+c.str("name"))
		}
	}
	return out
}

// reactionsOn replays the log into what is on the message now.
func (f *fakeSlack) reactionsOn(channel, ts string) map[string]bool {
	on := map[string]bool{}
	for _, e := range f.reactionLog(channel, ts) {
		if e[0] == '+' {
			on[e[1:]] = true
		} else {
			delete(on, e[1:])
		}
	}
	return on
}

// useFakeSlack points the world's Slack client at a stand-in server.
func (w *world) useFakeSlack() *fakeSlack {
	w.t.Helper()
	f := newFakeSlack(w.t)
	f.settle = w.svc.WaitBackground
	w.slack = kitslack.NewClientAt("xoxb-test", f.srv.URL)
	return f
}

// slackApp returns Kit's Slack event handler wired to this world: the
// scripted model, the world's Slack client and the agents router. The
// tenant is marked set up, as any workspace with agents is.
func (w *world) slackApp() *internal.App {
	w.t.Helper()
	if _, err := w.pool.Exec(w.ctx,
		`UPDATE tenants SET setup_complete = true WHERE id = $1`, w.tenant.ID); err != nil {
		w.t.Fatalf("marking tenant set up: %v", err)
	}
	return &internal.App{
		Pool: w.pool, Agent: w.loop, Agents: NewRouter(),
		SlackFor: func(*models.Tenant) (*kitslack.Client, error) { return w.slack, nil },
	}
}

// userOf loads the user behind a caller.
func (w *world) userOf(c *services.Caller) *models.User {
	w.t.Helper()
	u, err := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, c.UserID)
	if err != nil || u == nil {
		w.t.Fatalf("loading user: %v", err)
	}
	return u
}

// slackID returns a person's Slack user id.
func (w *world) slackID(userID uuid.UUID) string {
	w.t.Helper()
	return w.userOf(&services.Caller{UserID: userID}).SlackUserID
}

// slackEventJSON builds a Slack message or app_mention event body.
func slackEventJSON(t *testing.T, fields map[string]string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("encoding event: %v", err)
	}
	return b
}

// homeChannel gives an agent a home channel, as an admin would.
func (w *world) homeChannel(a *AgentDetail, channel string) {
	w.t.Helper()
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{HomeChannel: &channel}); err != nil {
		w.t.Fatalf("setting home channel: %v", err)
	}
}

// persona gives an agent an icon, as an admin would.
func (w *world) persona(a *AgentDetail, icon string) {
	w.t.Helper()
	if _, err := w.svc.Update(w.ctx, w.admin, a.Name, UpdateInput{IconEmoji: &icon}); err != nil {
		w.t.Fatalf("setting icon: %v", err)
	}
}

// isAgentRun reports whether a model request came from a named agent's
// run rather than from Kit's own loop: only a run can finish one.
func isAgentRun(req anthropic.Request) bool {
	for _, tl := range req.Tools {
		if tl.Name == toolFinishTaskRun {
			return true
		}
	}
	return false
}

// meeting lets a test prove that n things were in hand at the same
// moment: each arrival waits for the others. Run one after another, the
// first would wait out the timeout alone.
type meeting struct {
	mu      sync.Mutex
	want    int
	arrived int
	all     chan struct{}
	missed  bool
}

func newMeeting(n int) *meeting { return &meeting{want: n, all: make(chan struct{})} }

func (m *meeting) arrive() {
	m.mu.Lock()
	m.arrived++
	if m.arrived == m.want {
		close(m.all)
	}
	m.mu.Unlock()
	select {
	case <-m.all:
	case <-time.After(5 * time.Second):
		m.mu.Lock()
		m.missed = true
		m.mu.Unlock()
	}
}

func (m *meeting) met() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.arrived >= m.want && !m.missed
}
