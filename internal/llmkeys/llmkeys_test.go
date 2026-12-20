package llmkeys_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools/approval"
)

const (
	globalKey = "sk-ant-fake-global-0000"
	keyA      = "sk-ant-fake-tenant-a-1111"
	keyA2     = "sk-ant-fake-tenant-a-3333"
	keyB      = "sk-ant-fake-tenant-b-2222"
)

// fakeAPI stands in for api.anthropic.com: it records the key on every
// request and answers 200 unless a status is set for that key.
type fakeAPI struct {
	mu     sync.Mutex
	seen   []string
	status map[string]int
	srv    *httptest.Server
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{status: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		f.mu.Lock()
		f.seen = append(f.seen, key)
		status := f.status[key]
		f.mu.Unlock()
		if status != 0 {
			errType := "authentication_error"
			if status == http.StatusForbidden {
				errType = "permission_error"
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"` + errType + `","message":"refused"}}`))
			return
		}
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}]}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) setStatus(key string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[key] = status
}

func (f *fakeAPI) calls(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, k := range f.seen {
		if k == key {
			n++
		}
	}
	return n
}

func (f *fakeAPI) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) == 0 {
		return ""
	}
	return f.seen[len(f.seen)-1]
}

type fixture struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	enc  *crypto.Encryptor
	api  *fakeAPI
	llm  *anthropic.Client
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	enc, err := crypto.NewEncryptor(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("encryptor: %v", err)
	}
	llmkeys.ResetForTest()
	t.Cleanup(llmkeys.ResetForTest)
	api := newFakeAPI(t)
	return &fixture{
		t: t, ctx: context.Background(), pool: testdb.Open(t), enc: enc, api: api,
		llm: anthropic.NewClientAt(globalKey, api.srv.URL),
	}
}

// tenant creates a tenant with one admin user and returns both ids.
func (f *fixture) tenant() (tenantID, adminID uuid.UUID) {
	f.t.Helper()
	teamID := "T_llmkeys_" + uuid.NewString()
	tn, err := models.UpsertTenant(f.ctx, f.pool, teamID, "llmkeys-test", "encrypted-placeholder",
		models.SanitizeSlug("llmkeys-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		f.t.Fatalf("creating tenant: %v", err)
	}
	f.t.Cleanup(func() {
		if _, err := f.pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tn.ID); err != nil {
			f.t.Errorf("deleting tenant: %v", err)
		}
	})
	u, err := models.GetOrCreateUser(f.ctx, f.pool, tn.ID, "U"+strings.ToUpper(uuid.NewString()[:10]), "Ada Admin", "UTC")
	if err != nil {
		f.t.Fatalf("creating user: %v", err)
	}
	return tn.ID, u.ID
}

// store saves a tenant's key the way the setup form does (encrypted, with
// its suffix in the config) but without telling llmkeys, so tests control
// when the cache is invalidated.
func (f *fixture) store(tenantID, adminID uuid.UUID, key string) {
	f.t.Helper()
	ciphertext, err := f.enc.Encrypt(key)
	if err != nil {
		f.t.Fatalf("encrypting: %v", err)
	}
	f.storeCiphertext(tenantID, adminID, ciphertext, anthropic.KeySuffix(key))
}

func (f *fixture) storeCiphertext(tenantID, adminID uuid.UUID, ciphertext, suffix string) {
	f.t.Helper()
	p, err := models.CreatePendingIntegration(f.ctx, f.pool, tenantID, adminID, llmkeys.Provider, llmkeys.AuthType, nil, time.Minute)
	if err != nil {
		f.t.Fatalf("pending: %v", err)
	}
	if _, err := models.CompletePendingIntegration(f.ctx, f.pool, tenantID, p.ID, nil, &ciphertext, nil,
		map[string]any{llmkeys.ConfigKeySuffix: suffix}); err != nil {
		f.t.Fatalf("storing key: %v", err)
	}
}

// keyUsed makes one model call for the tenant and returns the key the API saw.
func (f *fixture) keyUsed(tenantID uuid.UUID) string {
	f.t.Helper()
	ctx := llmkeys.Stamp(f.ctx, f.pool, f.enc, tenantID)
	if _, err := f.llm.CreateMessage(ctx, &anthropic.Request{Model: "m", MaxTokens: 1}); err != nil {
		f.t.Fatalf("model call for %s: %v", tenantID, err)
	}
	return f.api.last()
}

// approvedClear returns a context carrying the approval of a real
// clear_anthropic_key card for tenantID, in the state cards.ResolveDecision
// leaves it in while the approved tool runs. The rows are written directly
// because the cards service can't be imported from here; the real path is
// exercised in internal/apps/anthropickey.
func (f *fixture) approvedClear(tenantID uuid.UUID) context.Context {
	f.t.Helper()
	return f.approvedClearBy(tenantID, true)
}

// approvedClearBy is approvedClear for a card the gate built or one a caller
// wrote (builtByGate false), which approves nothing.
func (f *fixture) approvedClearBy(tenantID uuid.UUID, builtByGate bool) context.Context {
	f.t.Helper()
	cardID, token := uuid.New(), uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO app_cards (id, tenant_id, kind, title, state) VALUES ($1, $2, 'decision', 'Remove the key?', 'resolving')`,
			[]any{cardID, tenantID}},
		{`INSERT INTO app_card_decisions (card_id, tenant_id, is_gate_artifact, built_by_gate, resolved_option_id, resolve_token)
		  VALUES ($1, $2, true, $4, 'approve', $3)`, []any{cardID, tenantID, token, builtByGate}},
		{`INSERT INTO app_card_decision_options (card_id, tenant_id, option_id, sort_order, label, tool_name)
		  VALUES ($1, $2, 'approve', 0, 'Remove key', $3)`, []any{cardID, tenantID, llmkeys.ToolClearKey}},
	} {
		if _, err := f.pool.Exec(f.ctx, q.sql, q.args...); err != nil {
			f.t.Fatalf("writing the approved card: %v", err)
		}
	}
	return approval.WithToken(f.ctx, approval.Mint(cardID, token))
}

// forged is a context carrying an approval token nobody approved: Mint and
// WithToken are exported, so anything can make one.
func forged(ctx context.Context) context.Context {
	return approval.WithToken(ctx, approval.Mint(uuid.New(), uuid.New()))
}

func TestStamp_TenantWithAKeyUsesIt_TenantWithoutStaysOnGlobal(t *testing.T) {
	f := newFixture(t)
	withKey, admin := f.tenant()
	without, _ := f.tenant()
	f.store(withKey, admin, keyA)

	if got := f.keyUsed(withKey); got != keyA {
		t.Errorf("tenant with a key called the API with %q, want its own", got)
	}
	if got := f.keyUsed(without); got != globalKey {
		t.Errorf("tenant without a key called the API with %q, want the global key", got)
	}
	info, ok := anthropic.StampedKey(llmkeys.Stamp(f.ctx, f.pool, f.enc, withKey))
	if !ok || info.Source != anthropic.KeySourceTenant || info.Suffix != "1111" || info.TenantID != withKey {
		t.Errorf("stamp = %+v, %v", info, ok)
	}
	info, ok = anthropic.StampedKey(llmkeys.Stamp(f.ctx, f.pool, f.enc, without))
	if !ok || info.Source != anthropic.KeySourceGlobal {
		t.Errorf("a tenant with no key must be stamped global (not left unstamped): %+v, %v", info, ok)
	}
	if _, ok := anthropic.StampedKey(llmkeys.Stamp(f.ctx, f.pool, f.enc, uuid.Nil)); ok {
		t.Error("a zero tenant id must leave the context unstamped")
	}
}

func TestStamp_CacheServesForAMinuteAndIsDroppedOnInvalidate(t *testing.T) {
	f := newFixture(t)
	tenant, admin := f.tenant()
	clock := time.Now()
	t.Cleanup(llmkeys.SetNowForTest(func() time.Time { return clock }))

	if got := f.keyUsed(tenant); got != globalKey {
		t.Fatalf("before any key: %q", got)
	}
	// Saved behind the cache's back: the cached "no key" still answers.
	f.store(tenant, admin, keyA)
	if got := f.keyUsed(tenant); got != globalKey {
		t.Fatalf("cache should still answer, got %q", got)
	}
	// What the setup form's save does.
	llmkeys.Invalidate(tenant)
	if got := f.keyUsed(tenant); got != keyA {
		t.Fatalf("after invalidating on save: %q, want the new key", got)
	}

	// Replaced behind the cache's back: stale until the entry is a minute old.
	f.store(tenant, admin, keyA2)
	clock = clock.Add(59 * time.Second)
	if got := f.keyUsed(tenant); got != keyA {
		t.Fatalf("at 59s the cache should still answer, got %q", got)
	}
	clock = clock.Add(2 * time.Second)
	if got := f.keyUsed(tenant); got != keyA2 {
		t.Fatalf("after the TTL: %q, want the replaced key", got)
	}

	// Clear invalidates too: the very next call is back on the global key.
	removed, err := llmkeys.Clear(f.approvedClear(tenant), f.pool, tenant, admin, true)
	if err != nil || !removed {
		t.Fatalf("Clear = %v, %v", removed, err)
	}
	if got := f.keyUsed(tenant); got != globalKey {
		t.Fatalf("after clearing: %q, want the global key", got)
	}
}

func TestStamp_OneTenantsKeyIsNeverReturnedForAnother(t *testing.T) {
	f := newFixture(t)
	a, adminA := f.tenant()
	b, adminB := f.tenant()
	c, _ := f.tenant() // no key
	f.store(a, adminA, keyA)
	f.store(b, adminB, keyB)

	want := map[uuid.UUID]string{a: "1111", b: "2222", c: ""}
	check := func(when string) {
		t.Helper()
		for id, suffix := range want {
			info, ok := anthropic.StampedKey(llmkeys.Stamp(f.ctx, f.pool, f.enc, id))
			if !ok || info.Suffix != suffix {
				t.Fatalf("%s: tenant %s stamped with suffix %q, want %q", when, id, info.Suffix, suffix)
			}
			if suffix != "" && info.TenantID != id {
				t.Fatalf("%s: tenant %s got a key belonging to %s", when, id, info.TenantID)
			}
		}
	}
	check("cold cache")
	check("warm cache")

	// Hammer all three at once, invalidating as we go: every answer must
	// still be the asker's own.
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ids := []uuid.UUID{a, b, c}
			id := ids[i%3]
			if i%7 == 0 {
				llmkeys.Invalidate(ids[(i+1)%3])
			}
			info, ok := anthropic.StampedKey(llmkeys.Stamp(f.ctx, f.pool, f.enc, id))
			if !ok || info.Suffix != want[id] {
				t.Errorf("concurrent: tenant %s stamped with suffix %q, want %q", id, info.Suffix, want[id])
			}
		}(i)
	}
	wg.Wait()

	// Invalidating or clearing one tenant leaves the others exactly as they were.
	llmkeys.Invalidate(a)
	check("after invalidating A")
	if _, err := llmkeys.Clear(f.approvedClear(a), f.pool, a, adminA, true); err != nil {
		t.Fatalf("clearing A: %v", err)
	}
	want[a] = ""
	check("after clearing A")
	if got := f.keyUsed(b); got != keyB {
		t.Errorf("B's calls after A was cleared used %q", got)
	}
	if got := f.keyUsed(a); got != globalKey {
		t.Errorf("A's calls after it was cleared used %q, want the global key (never B's)", got)
	}
}

func TestStamp_AKeyThatCannotBeOpenedFailsTheCallInsteadOfUsingGlobal(t *testing.T) {
	f := newFixture(t)
	tenant, admin := f.tenant()
	f.storeCiphertext(tenant, admin, "not-valid-ciphertext", "zzzz")

	ctx := llmkeys.Stamp(f.ctx, f.pool, f.enc, tenant)
	_, err := f.llm.CreateMessage(ctx, &anthropic.Request{Model: "m", MaxTokens: 1})
	if err == nil {
		t.Fatal("the call should fail when the tenant's key can't be decrypted")
	}
	if n := f.api.calls(globalKey); n != 0 {
		t.Fatalf("the call fell back to the global key (%d requests)", n)
	}
	// What a run records must not say "global": no key was usable.
	if got := f.llm.KeyInfo(ctx); got.Source != anthropic.KeySourceUnavailable || got.Suffix != "" {
		t.Errorf("KeyInfo for an unreadable key = %+v, want source unavailable", got)
	}
}

// Every request for a tenant whose key can't be read hits the failure, so
// the error is logged once a minute per tenant, not once per request.
func TestStamp_UnreadableKeyIsLoggedAtMostOnceAMinutePerTenant(t *testing.T) {
	f := newFixture(t)
	tenant, admin := f.tenant()
	other, otherAdmin := f.tenant()
	f.storeCiphertext(tenant, admin, "not-valid-ciphertext", "zzzz")
	f.storeCiphertext(other, otherAdmin, "not-valid-ciphertext", "yyyy")
	clock := time.Now()
	t.Cleanup(llmkeys.SetNowForTest(func() time.Time { return clock }))
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	logged := func() int { return strings.Count(logs.String(), "looking up the tenant's Anthropic key") }

	for range 50 {
		llmkeys.Stamp(f.ctx, f.pool, f.enc, tenant)
	}
	if n := logged(); n != 1 {
		t.Fatalf("50 failed lookups logged %d times, want 1", n)
	}
	llmkeys.Stamp(f.ctx, f.pool, f.enc, other)
	if n := logged(); n != 2 {
		t.Fatalf("another tenant's failure should be logged too (%d lines)", n)
	}
	clock = clock.Add(61 * time.Second)
	llmkeys.Stamp(f.ctx, f.pool, f.enc, tenant)
	if n := logged(); n != 3 {
		t.Fatalf("a minute later the failure should be logged again (%d lines)", n)
	}
}
