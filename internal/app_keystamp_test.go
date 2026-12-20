package internal

// App.HandleSlackEvent is where a Slack message becomes a tenant's work.
// It starts from context.Background(), so it is the one place that has to
// put the tenant's Anthropic key on the context itself. These tests drive
// the real handler (real tenant lookup, real agent loop) and look at the
// key each request to Anthropic carried.
//
// Slack is faked at the transport: the Slack client builds its own
// http.Client with no Transport, so it uses http.DefaultTransport, which
// the test swaps for one that answers slack.com itself and passes every
// other host through. Nothing here reaches the network.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
)

// slackStandIn answers every slack.com API call with ok and records what
// was posted.
type slackStandIn struct {
	mu    sync.Mutex
	posts []string // chat.postMessage and chat.update texts
	next  http.RoundTripper
}

func (s *slackStandIn) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "slack.com" {
		return s.next.RoundTrip(r)
	}
	body, _ := io.ReadAll(r.Body)
	if method := strings.TrimPrefix(r.URL.Path, "/api/"); method == "chat.postMessage" || method == "chat.update" {
		text := ""
		if form, err := url.ParseQuery(string(body)); err == nil && form.Get("text") != "" {
			text = form.Get("text")
		} else {
			var payload struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(body, &payload)
			text = payload.Text
		}
		s.mu.Lock()
		s.posts = append(s.posts, text)
		s.mu.Unlock()
	}
	reply := `{"ok":true,"ts":"1700000000.000200","channel":{"id":"D0KEYSTAMP"},"user":{"id":"U0","real_name":"Test","tz":"UTC","profile":{"display_name":"Test"}},"messages":[]}`
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewBufferString(reply)), Request: r,
	}, nil
}

func (s *slackStandIn) posted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.posts...)
}

func fakeSlack(t *testing.T) *slackStandIn {
	t.Helper()
	s := &slackStandIn{next: http.DefaultTransport}
	http.DefaultTransport = s
	t.Cleanup(func() { http.DefaultTransport = s.next })
	return s
}

type slackWorld struct {
	t     *testing.T
	app   *App
	api   *llmkeystest.API
	slack *slackStandIn
}

// newSlackWorld builds an App the way NewApp does, against stand-ins.
// With configureDefaults false, llmkeys' process defaults stay unset, so
// the agent loop's own stamp does nothing and the only thing that can put
// a key on the context is HandleSlackEvent itself.
func newSlackWorld(t *testing.T, configureDefaults bool) *slackWorld {
	t.Helper()
	pool := testdb.Open(t)
	enc := llmkeystest.Encryptor(t)
	if configureDefaults {
		llmkeystest.Configure(t, pool, enc)
	}
	api := llmkeystest.NewAPI(t)
	llm := api.Client()
	return &slackWorld{
		t: t, api: api, slack: fakeSlack(t),
		app: &App{
			Pool: pool, Encryptor: enc, LLM: llm, BaseURL: "http://kit.test",
			Agent: agent.NewAgent(pool, llm, nil, "http://kit.test"),
		},
	}
}

// workspace creates an installed tenant and returns it with its team ID.
func (w *slackWorld) workspace(name string) (*models.Tenant, string) {
	w.t.Helper()
	ctx := context.Background()
	botToken, err := w.app.Encryptor.Encrypt("xoxb-fake-bot-token")
	if err != nil {
		w.t.Fatalf("encrypting bot token: %v", err)
	}
	teamID := "T_slackkey_" + uuid.NewString()
	tenant, err := models.UpsertTenant(ctx, w.app.Pool, teamID, name, botToken,
		models.SanitizeSlug("slackkey-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		w.t.Fatalf("creating tenant: %v", err)
	}
	w.t.Cleanup(func() { _, _ = w.app.Pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tenant.ID) })
	if _, err := w.app.Pool.Exec(ctx, `UPDATE tenants SET setup_complete = true WHERE id = $1`, tenant.ID); err != nil {
		w.t.Fatalf("marking setup complete: %v", err)
	}
	return tenant, teamID
}

// dm delivers a direct message to Kit the way Slack's Events API does.
func (w *slackWorld) dm(teamID, text string) {
	w.t.Helper()
	event, _ := json.Marshal(map[string]any{
		"type": "message", "channel_type": "im", "channel": "D" + strings.ToUpper(uuid.NewString()[:8]),
		"user": "U" + strings.ToUpper(uuid.NewString()[:8]), "text": text, "ts": "1700000000.000100", "team_id": teamID,
	})
	w.app.HandleSlackEvent(teamID, event, "message")
}

func TestHandleSlackEvent_ModelCallsUseTheTenantsKey(t *testing.T) {
	w := newSlackWorld(t, false)
	const tenantKey = "sk-ant-fake-tenant-8282"
	keyed, keyedTeam := w.workspace("keyed")
	_, plainTeam := w.workspace("plain")
	admin, err := models.GetOrCreateUser(context.Background(), w.app.Pool, keyed.ID, "U_KEYOWNER", "Owner", "UTC")
	if err != nil {
		t.Fatalf("creating user: %v", err)
	}
	llmkeystest.StoreKey(t, w.app.Pool, w.app.Encryptor, keyed.ID, admin.ID, tenantKey)
	noUnstamped := llmkeystest.WatchUnstamped(t)

	w.dm(keyedTeam, "what's on tonight?")
	fromKeyed := w.api.Keys()
	if len(fromKeyed) == 0 {
		t.Fatal("the Slack message never reached the model")
	}
	for i, k := range fromKeyed {
		if k != tenantKey {
			t.Errorf("model call %d for the tenant with its own key used %q", i+1, k)
		}
	}

	w.dm(plainTeam, "what's on tonight?")
	fromPlain := w.api.Keys()[len(fromKeyed):]
	if len(fromPlain) == 0 {
		t.Fatal("the second workspace's message never reached the model")
	}
	for i, k := range fromPlain {
		if k != llmkeystest.GlobalKey {
			t.Errorf("model call %d for the tenant without a key used %q, want the global key", i+1, k)
		}
	}
	noUnstamped()
	if len(w.slack.posted()) == 0 {
		t.Error("Kit never replied in Slack")
	}
}

// With the workspace's key rejected, a message to Kit can't be answered by
// the model. The person still gets a reply saying why and where an admin
// fixes it; before this they got nothing, and "ask Kit to clear the key"
// was a dead end.
func TestHandleSlackEvent_RejectedKeyGetsAFixedReplyNotSilence(t *testing.T) {
	w := newSlackWorld(t, true)
	const tenantKey = "sk-ant-fake-tenant-8383"
	tenant, teamID := w.workspace("rejected")
	admin, err := models.GetOrCreateUser(context.Background(), w.app.Pool, tenant.ID, "U_KEYOWNER", "Owner", "UTC")
	if err != nil {
		t.Fatalf("creating user: %v", err)
	}
	llmkeystest.StoreKey(t, w.app.Pool, w.app.Encryptor, tenant.ID, admin.ID, tenantKey)
	w.api.Reject(tenantKey)

	w.dm(teamID, "clear the Anthropic key")
	llmkeys.Wait()

	var notice string
	for _, p := range w.slack.posted() {
		if strings.Contains(p, "rejected") {
			notice = p
		}
	}
	wantLink := "http://kit.test/" + tenant.Slug + "/web/admin/integrations"
	if notice == "" || !strings.Contains(notice, "8383") || !strings.Contains(notice, wantLink) {
		t.Fatalf("the person should be told the key was rejected and where to fix it (%s); Slack got %q", wantLink, w.slack.posted())
	}
	if strings.Contains(notice, tenantKey) {
		t.Error("the notice leaked the key")
	}
	for i, k := range w.api.Keys() {
		if k != tenantKey {
			t.Fatalf("model call %d used %q: a rejected key must never fall back to the global key", i+1, k)
		}
	}
	if st, err := llmkeys.GetStatus(context.Background(), w.app.Pool, tenant.ID); err != nil || st.RejectedAt == "" {
		t.Errorf("the key should be marked rejected: %+v, %v", st, err)
	}
}
