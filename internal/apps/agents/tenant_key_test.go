package agents

// Phase P4 of docs/agent-swarm.md: a run uses the tenant's own Anthropic
// key when it has one and records which key it ran on.

import (
	"context"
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
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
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

	loop := agent.NewAgent(w.pool, anthropic.NewClientAt(testGlobalKey, k.srv.URL), nil, "")
	w.sched = scheduler.New(w.pool, enc, loop)
	instance.agent = loop
	instance.enc = enc
	llmkeys.Configure(w.pool, enc)
	w.t.Cleanup(func() {
		instance.enc = nil
		llmkeys.Configure(nil, nil)
		anthropic.SetKeyRejectedHook(nil)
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
	anthropic.ResetUnstampedCallSites()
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
	if sites := anthropic.UnstampedCallSites(); len(sites) != 0 {
		t.Errorf("the run made unstamped model calls from: %v", sites)
	}
}

func TestRun_TenantWithoutAKeyRunsOnGlobalAndRecordsIt(t *testing.T) {
	w := newWorld(t)
	anthropic.ResetUnstampedCallSites()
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
	if sites := anthropic.UnstampedCallSites(); len(sites) != 0 {
		t.Errorf("the run made unstamped model calls from: %v", sites)
	}
}

// The key is revoked between the run's first and second model calls. The
// run fails, the task says why, the admins are told, and nothing is
// retried on Kit's key.
func TestRun_KeyRevokedMidRunFailsTheRunAndTellsAdmins(t *testing.T) {
	w := newWorld(t)
	api := w.withKeys()
	type notice struct {
		tenant uuid.UUID
		body   string
	}
	var notices []notice
	llmkeys.SetAdminNotifier(func(_ context.Context, id uuid.UUID, _, body string) {
		notices = append(notices, notice{id, body})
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
	if len(notices) != 1 || notices[0].tenant != w.tenant.ID || !strings.Contains(notices[0].body, "5151") {
		t.Fatalf("the tenant's admins should be told once: %+v", notices)
	}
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
	anthropic.ResetUnstampedCallSites()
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
	if sites := anthropic.UnstampedCallSites(); len(sites) != 0 {
		t.Errorf("unstamped model calls from: %v", sites)
	}
}
