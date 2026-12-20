package agents

// Phase P4 of docs/agent-swarm.md: a run uses the tenant's own Anthropic
// key when it has one and records which key it ran on.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
	kitslack "github.com/mrdon/kit/internal/slack"
)

const (
	testGlobalKey = "sk-ant-fake-global-0000"
	testTenantKey = "sk-ant-usr-fake-tenant-5151"
)

// keyedAPI fronts the scripted model: it records the key on each request
// and, once revoke is called, answers the tenant key with 401.
type keyedAPI struct {
	mu      sync.Mutex
	keys    []string
	revoked bool
	srv     *httptest.Server
}

func (k *keyedAPI) seen() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.keys...)
}

func (k *keyedAPI) revoke() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.revoked = true
}

// withKeys rewires the world so the loop and the scheduler can open a
// tenant key, and model calls go through a key-recording front.
func (w *world) withKeys() *keyedAPI {
	w.t.Helper()
	enc, err := crypto.NewEncryptor(strings.Repeat("ab", 32))
	if err != nil {
		w.t.Fatalf("encryptor: %v", err)
	}
	k := &keyedAPI{}
	k.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		k.mu.Lock()
		k.keys = append(k.keys, key)
		dead := k.revoked && key == testTenantKey
		k.mu.Unlock()
		if dead {
			rw.WriteHeader(http.StatusUnauthorized)
			_, _ = rw.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
			return
		}
		w.llm.serve(rw, r)
	}))
	w.t.Cleanup(k.srv.Close)

	loop := agent.NewAgent(w.pool, anthropic.NewClientAt(testGlobalKey, k.srv.URL), nil, "http://kit.test")
	w.sched = scheduler.New(w.pool, enc, loop)
	instance.agent = loop
	instance.enc = enc
	llmkeys.Configure(w.pool, enc)
	w.t.Cleanup(func() {
		llmkeys.Wait()
		instance.enc = nil
		llmkeys.Configure(nil, nil)
		anthropic.SetKeyRejectedHook(nil)
		anthropic.SetKeyAcceptedHook(nil)
	})

	// Store the tenant's key the way the setup form does.
	ciphertext, err := enc.Encrypt(testTenantKey)
	if err != nil {
		w.t.Fatalf("encrypting: %v", err)
	}
	p, err := models.CreatePendingIntegration(w.ctx, w.pool, w.tenant.ID, w.admin.UserID, llmkeys.Provider, llmkeys.AuthType, nil, time.Minute)
	if err != nil {
		w.t.Fatalf("pending: %v", err)
	}
	if _, err := models.CompletePendingIntegration(w.ctx, w.pool, w.tenant.ID, p.ID, nil, &ciphertext, nil,
		map[string]any{llmkeys.ConfigKeySuffix: anthropic.KeySuffix(testTenantKey)}); err != nil {
		w.t.Fatalf("storing key: %v", err)
	}
	llmkeys.Invalidate(w.tenant.ID)
	return k
}

func TestRun_UsesTheTenantsKeyAndRecordsIt(t *testing.T) {
	w := newWorld(t)
	api := w.withKeys()
	noUnstamped := llmkeystest.WatchUnstamped(t)
	promo := w.agent("Promo Writer", "add_task_comment")
	tk := w.assign("Write a post for trivia night", promo.UserID)

	w.llm.script(
		callTool("add_task_comment", map[string]any{"task_id": tk.ID.String(), "content": "Draft."}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Drafted.", "outcome": OutcomeDone}),
	)
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusCompleted {
		t.Fatalf("run status = %s (error %q), want completed", run.Status, run.Error)
	}
	if run.KeySource != "tenant" || run.KeySuffix != "5151" {
		t.Errorf("run recorded key_source=%q key_suffix=%q, want tenant/5151", run.KeySource, run.KeySuffix)
	}
	keys := api.seen()
	if len(keys) != 2 {
		t.Fatalf("want 2 model calls, saw %d", len(keys))
	}
	for i, k := range keys {
		if k != testTenantKey {
			t.Errorf("model call %d used %q, want the tenant's key", i+1, k)
		}
	}
	noUnstamped()
}

func TestRun_TenantWithoutAKeyRunsOnGlobalAndRecordsIt(t *testing.T) {
	w := newWorld(t)
	noUnstamped := llmkeystest.WatchUnstamped(t)
	promo := w.agent("Promo Writer")
	w.assign("Write a post for trivia night", promo.UserID)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}))
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusCompleted {
		t.Fatalf("run status = %s (error %q), want completed", run.Status, run.Error)
	}
	// The harness's global key is "test-key".
	if run.KeySource != "global" || run.KeySuffix != "-key" {
		t.Errorf("run recorded key_source=%q key_suffix=%q, want global/-key", run.KeySource, run.KeySuffix)
	}
	noUnstamped()
}

// The key is revoked between the run's first and second model calls. The
// run fails, the task says why, the admins are told, and nothing is
// retried on Kit's key.
func TestRun_KeyRevokedMidRunFailsTheRunAndTellsAdmins(t *testing.T) {
	w := newWorld(t)
	api := w.withKeys()
	var (
		mu      sync.Mutex
		notices []llmkeys.RejectedNotice
	)
	llmkeys.SetAdminNotifier(func(_ context.Context, n llmkeys.RejectedNotice) {
		mu.Lock()
		defer mu.Unlock()
		notices = append(notices, n)
	})
	t.Cleanup(func() { llmkeys.SetAdminNotifier(nil) })

	promo := w.agent("Promo Writer", "add_task_comment")
	tk := w.assign("Write a post for trivia night", promo.UserID)
	w.llm.script(
		callTool("add_task_comment", map[string]any{"task_id": tk.ID.String(), "content": "Draft."}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Drafted.", "outcome": OutcomeDone}),
	)
	w.llm.onCall = func(n int) {
		if n == 1 {
			api.revoke() // takes effect from the second call
		}
	}
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusFailed {
		t.Fatalf("run status = %s, want failed", run.Status)
	}
	if !strings.Contains(run.Error, "rejected this workspace's API key") {
		t.Errorf("run error should say the key was rejected, got %q", run.Error)
	}
	if run.KeySource != "tenant" {
		t.Errorf("run key_source = %q, want tenant", run.KeySource)
	}
	keys := api.seen()
	if len(keys) != 2 {
		t.Fatalf("want 2 model calls (one good, one rejected), saw %v", len(keys))
	}
	for i, k := range keys {
		if k != testTenantKey {
			t.Fatalf("model call %d used %q: a rejected tenant key must never fall back to the global key", i+1, k)
		}
	}
	llmkeys.Wait()
	mu.Lock()
	if len(notices) != 1 || notices[0] != (llmkeys.RejectedNotice{TenantID: w.tenant.ID, KeySuffix: "5151"}) {
		t.Fatalf("the tenant's admins should be told once: %+v", notices)
	}
	mu.Unlock()
	reloaded, events := w.taskNow(tk.ID)
	if reloaded.Status != "blocked" {
		t.Errorf("task status = %s, want blocked", reloaded.Status)
	}
	if said := strings.Join(commentsBy(events, promo.UserID), "\n"); !strings.Contains(said, "rejected") {
		t.Errorf("the task should say why the run failed, got: %s", said)
	}
	for _, s := range append([]string{run.Error}, commentsBy(events, promo.UserID)...) {
		if strings.Contains(s, testTenantKey) {
			t.Error("the key leaked into the run's error or the task")
		}
	}
}

// The agent loop stamps its tenant's key itself, whatever context it is
// handed: unstamped (a goroutine started from context.Background) or
// stamped for something else. Every caller of the loop is covered by this.
func TestAgentLoop_StampsItsTenantsKeyWhateverContextItIsGiven(t *testing.T) {
	w := newWorld(t)
	api := w.withKeys()
	noUnstamped := llmkeystest.WatchUnstamped(t)
	user, err := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, w.maya.UserID)
	if err != nil || user == nil {
		t.Fatalf("loading user: %v", err)
	}
	contexts := map[string]context.Context{
		"unstamped":              context.Background(),
		"stamped global":         anthropic.WithGlobalKey(context.Background()),
		"stamped another tenant": anthropic.WithKey(context.Background(), uuid.New(), "sk-ant-fake-other-tenant-9090"),
	}
	n := 0
	for name, ctx := range contexts {
		n++
		session, err := models.GetOrCreateSession(w.ctx, w.pool, w.tenant.ID, "C_loop_"+uuid.NewString()[:8], "", user.ID)
		if err != nil {
			t.Fatalf("creating session: %v", err)
		}
		w.llm.script(say("Hello."))
		if err := instance.agent.Run(ctx, agent.RunInput{
			Slack: w.slack, Tenant: w.tenant, User: user, Session: session,
			Channel: session.SlackChannelID, UserText: "hi", Model: "claude-test",
		}); err != nil {
			t.Fatalf("%s: run: %v", name, err)
		}
		keys := api.seen()
		if len(keys) != n || keys[n-1] != testTenantKey {
			t.Fatalf("%s: the loop's model call used %q, want the tenant's key (calls so far %d)", name, keys[len(keys)-1], len(keys))
		}
	}
	noUnstamped()
}

// A person writes to Kit while the workspace's key is rejected. The model
// can't be called to write a reply, so the loop sends a fixed one: without
// it they get silence, and an admin trying to fix the key by asking Kit
// gets nowhere. It says where the fix is and never shows the key.
func TestAgentLoop_RejectedKeyTellsThePersonWhoWroteWhereToFixIt(t *testing.T) {
	w := newWorld(t)
	api := w.withKeys()
	api.revoke()
	user, err := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, w.maya.UserID)
	if err != nil || user == nil {
		t.Fatalf("loading user: %v", err)
	}
	session, err := models.GetOrCreateSession(w.ctx, w.pool, w.tenant.ID, "D_rejected_"+uuid.NewString()[:8], "", user.ID)
	if err != nil {
		t.Fatalf("creating session: %v", err)
	}
	sentBefore := len(w.slack.Captured)

	err = instance.agent.Run(context.Background(), agent.RunInput{
		Slack: w.slack, Tenant: w.tenant, User: user, Session: session,
		Channel: session.SlackChannelID, UserText: "clear the Anthropic key", Model: "claude-test",
	})
	var rejected *anthropic.KeyRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("run err = %v, want the KeyRejectedError (the run still fails)", err)
	}
	var sent []kitslack.CapturedMessage
	for _, m := range w.slack.Captured[sentBefore:] {
		if m.Text != "_Thinking..._" { // the loop's status line
			sent = append(sent, m)
		}
	}
	if len(sent) != 1 {
		t.Fatalf("want exactly one message to the person who wrote, got %d: %+v", len(sent), sent)
	}
	msg := sent[0]
	wantLink := "http://kit.test/" + w.tenant.Slug + "/web/admin/integrations"
	if msg.Channel != session.SlackChannelID || !strings.Contains(msg.Text, "5151") || !strings.Contains(msg.Text, wantLink) {
		t.Errorf("the notice should go to their conversation, name the key's suffix and link %s; got %+v", wantLink, msg)
	}
	if strings.Contains(msg.Text, testTenantKey) {
		t.Error("the notice leaked the key")
	}
	for i, k := range api.seen() {
		if k != testTenantKey {
			t.Fatalf("model call %d used %q: nothing may fall back to the global key", i+1, k)
		}
	}
	if len(api.seen()) != 1 {
		t.Errorf("the notice must not cost a model call: saw %d calls, want the 1 that was rejected", len(api.seen()))
	}
}

// When the tenant's key can't be loaded at all, the run fails and is
// recorded as having had no usable key, not as a run on Kit's.
func TestRun_UnreadableKeyIsNotRecordedAsGlobal(t *testing.T) {
	w := newWorld(t)
	api := w.withKeys()
	if _, err := w.pool.Exec(w.ctx,
		`UPDATE integrations SET primary_token = 'not-valid-ciphertext' WHERE tenant_id = $1 AND provider = $2`,
		w.tenant.ID, llmkeys.Provider); err != nil {
		t.Fatalf("corrupting the stored key: %v", err)
	}
	llmkeys.Invalidate(w.tenant.ID)
	promo := w.agent("Promo Writer")
	w.assign("Write a post for trivia night", promo.UserID)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}))
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusFailed {
		t.Fatalf("run status = %s, want failed", run.Status)
	}
	if run.KeySource != "unavailable" || run.KeySuffix != "" {
		t.Errorf("run recorded key_source=%q key_suffix=%q, want unavailable and no suffix", run.KeySource, run.KeySuffix)
	}
	if n := len(api.seen()); n != 0 {
		t.Errorf("%d model calls went out with no usable key", n)
	}
}

// A person writes while the workspace's own key is resting after a 429
// that asked for longer than they should be kept waiting. They are told
// it is the key's rate limit and roughly how long, not that their
// conversation is too long: a new thread would meet the same rest.
func TestAgentLoop_RestingKeyTellsThePersonItIsTheRateLimitAndHowLong(t *testing.T) {
	w := newWorld(t)
	api := w.withKeys()
	w.llm.refuse = func(anthropic.Request) (int, string) { return http.StatusTooManyRequests, "45" }
	user, err := models.GetUserByID(w.ctx, w.pool, w.tenant.ID, w.maya.UserID)
	if err != nil || user == nil {
		t.Fatalf("loading user: %v", err)
	}
	session, err := models.GetOrCreateSession(w.ctx, w.pool, w.tenant.ID, "D_resting_"+uuid.NewString()[:8], "", user.ID)
	if err != nil {
		t.Fatalf("creating session: %v", err)
	}
	sentBefore := len(w.slack.Captured)

	start := time.Now()
	err = instance.agent.Run(context.Background(), agent.RunInput{
		Slack: w.slack, Tenant: w.tenant, User: user, Session: session,
		Channel: session.SlackChannelID, UserText: "what's on tonight?", Model: "claude-resting-" + uuid.NewString()[:8],
	})
	if err != nil {
		t.Fatalf("run err = %v, want nil: the person was told", err)
	}
	if took := time.Since(start); took > anthropic.InteractiveRetryBudget {
		t.Fatalf("a 45s rest held the person for %s", took.Round(time.Second))
	}
	if n := len(api.seen()); n != 1 {
		t.Errorf("model calls = %d, want 1: the rest is past an interactive budget, so nothing retries", n)
	}
	var said []string
	for _, m := range w.slack.Captured[sentBefore:] {
		if m.Text != "_Thinking..._" {
			said = append(said, m.Text)
		}
	}
	notice := strings.Join(said, "\n")
	if !strings.Contains(notice, "rate limit") || !strings.Contains(notice, "about a minute") {
		t.Errorf("the notice should name the rate limit and roughly how long, got %q", notice)
	}
	if strings.Contains(notice, "getting too long") || strings.Contains(notice, testTenantKey) {
		t.Errorf("the notice blames the conversation or leaks the key: %q", notice)
	}
}

// A run's cost sums every stretch, so its key must not name only the
// last one: resumed on a different key, it is recorded as mixed.
func TestRun_ResumedOnAnotherKeyIsRecordedAsMixed(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Promo Writer")
	w.assign("Write a post", a.UserID)
	run := w.onlyRun()
	session, err := models.GetOrCreateSession(w.ctx, w.pool, w.tenant.ID, "run-"+uuid.NewString()[:8], "", a.UserID)
	if err != nil {
		t.Fatalf("creating session: %v", err)
	}
	tenantKey := anthropic.KeyInfo{Source: anthropic.KeySourceTenant, Suffix: "5151"}
	globalKey := anthropic.KeyInfo{Source: anthropic.KeySourceGlobal, Suffix: "0000"}
	park := func() {
		t.Helper()
		if _, err := w.pool.Exec(w.ctx, `UPDATE agent_runs SET status = 'waiting_decision' WHERE tenant_id = $1 AND id = $2`,
			w.tenant.ID, run.ID); err != nil {
			t.Fatalf("parking the run: %v", err)
		}
	}
	start := func(key anthropic.KeyInfo, wantSource, wantSuffix string) {
		t.Helper()
		ok, err := markRunStarted(w.ctx, w.pool, w.tenant.ID, run.ID, session.ID, "claude-test", key)
		if err != nil || !ok {
			t.Fatalf("markRunStarted = %v, %v", ok, err)
		}
		got, err := getRun(w.ctx, w.pool, w.tenant.ID, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.KeySource != wantSource || got.KeySuffix != wantSuffix {
			t.Errorf("after a stretch on %s/%s the run records %s/%s, want %s/%s",
				key.Source, key.Suffix, got.KeySource, got.KeySuffix, wantSource, wantSuffix)
		}
	}
	// The first stretch is never mixed, though the column defaults to
	// 'global' before any stretch ran.
	start(tenantKey, "tenant", "5151")
	park()
	start(tenantKey, "tenant", "5151")
	park()
	start(globalKey, keySourceMixed, "0000")
	park()
	start(globalKey, keySourceMixed, "0000")
}
