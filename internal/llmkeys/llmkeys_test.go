package llmkeys_test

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
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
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

func approved(ctx context.Context) context.Context {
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
	removed, err := llmkeys.Clear(approved(f.ctx), f.pool, tenant, admin, true)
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
	if _, err := llmkeys.Clear(approved(f.ctx), f.pool, a, adminA, true); err != nil {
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
}

func TestClear_OnlyWithAnApprovalTokenOnTheContext(t *testing.T) {
	f := newFixture(t)
	tenant, admin := f.tenant()
	f.store(tenant, admin, keyA)

	if _, err := llmkeys.Clear(f.ctx, f.pool, tenant, admin, true); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
		t.Fatalf("Clear without approval: err = %v, want ErrClearNeedsApproval", err)
	}
	// The delete underneath is guarded too, whoever calls it.
	integ, err := models.GetIntegration(f.ctx, f.pool, tenant, llmkeys.Provider, llmkeys.AuthType, nil)
	if err != nil || integ == nil {
		t.Fatalf("key should still be stored: %v, %v", integ, err)
	}
	if err := models.DeleteIntegration(f.ctx, f.pool, tenant, integ.ID, admin, true); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
		t.Fatalf("models.DeleteIntegration without approval: err = %v, want ErrClearNeedsApproval", err)
	}
	if got := f.keyUsed(tenant); got != keyA {
		t.Fatalf("key should be untouched, calls used %q", got)
	}

	removed, err := llmkeys.Clear(approved(f.ctx), f.pool, tenant, admin, true)
	if err != nil || !removed {
		t.Fatalf("approved Clear = %v, %v", removed, err)
	}
	if st, _ := llmkeys.GetStatus(f.ctx, f.pool, tenant); st.Source != anthropic.KeySourceGlobal {
		t.Errorf("status after clear = %+v", st)
	}
	removed, err = llmkeys.Clear(approved(f.ctx), f.pool, tenant, admin, true)
	if err != nil || removed {
		t.Errorf("clearing twice should be a no-op: %v, %v", removed, err)
	}
}

func TestRejectedKey_FailsTheCall_MarksTheKey_NotifiesAdminsOnce(t *testing.T) {
	f := newFixture(t)
	tenant, admin := f.tenant()
	other, otherAdmin := f.tenant()
	f.store(tenant, admin, keyA)
	f.store(other, otherAdmin, keyB)

	llmkeys.Configure(f.pool, f.enc)
	t.Cleanup(func() { anthropic.SetKeyRejectedHook(nil) })
	type notice struct {
		tenant      uuid.UUID
		title, body string
	}
	var notices []notice
	llmkeys.SetAdminNotifier(func(_ context.Context, id uuid.UUID, title, body string) {
		notices = append(notices, notice{id, title, body})
	})

	f.api.setStatus(keyA, http.StatusUnauthorized)
	for range 3 {
		_, err := f.llm.CreateMessage(llmkeys.StampTenant(f.ctx, tenant), &anthropic.Request{Model: "m", MaxTokens: 1})
		var rej *anthropic.KeyRejectedError
		if !errors.As(err, &rej) {
			t.Fatalf("err = %v, want KeyRejectedError", err)
		}
	}
	if n := f.api.calls(globalKey); n != 0 {
		t.Fatalf("a rejected tenant key fell back to the global key (%d requests)", n)
	}
	if len(notices) != 1 || notices[0].tenant != tenant {
		t.Fatalf("admins should be told once, for this tenant: %+v", notices)
	}
	if !strings.Contains(notices[0].body, "1111") || strings.Contains(notices[0].body, keyA) {
		t.Errorf("the notice should name the suffix and never the key: %q", notices[0].body)
	}
	st, err := llmkeys.GetStatus(f.ctx, f.pool, tenant)
	if err != nil || st.RejectedAt == "" || st.RejectedStatus != http.StatusUnauthorized {
		t.Errorf("status should record the rejection: %+v, %v", st, err)
	}
	// The other tenant is untouched.
	if got := f.keyUsed(other); got != keyB {
		t.Errorf("other tenant used %q", got)
	}
	if st, _ := llmkeys.GetStatus(f.ctx, f.pool, other); st.RejectedAt != "" {
		t.Errorf("other tenant was marked rejected: %+v", st)
	}

	// Saving a working key clears the mark, and a later rejection of the
	// new key is a new notice.
	f.store(tenant, admin, keyA2)
	llmkeys.Invalidate(tenant)
	if st, _ := llmkeys.GetStatus(f.ctx, f.pool, tenant); st.RejectedAt != "" || st.Suffix != "3333" {
		t.Errorf("status after replacing the key = %+v", st)
	}
	if got := f.keyUsed(tenant); got != keyA2 {
		t.Errorf("after replacing the key, calls used %q", got)
	}
}
