// Package llmkeystest is for tests that need a tenant with its own
// Anthropic key and a stand-in for api.anthropic.com that shows which key
// each request used. Nothing in it is a real key or makes a live call.
package llmkeystest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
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
)

// GlobalKey is the fake global key a test client should be built with.
const GlobalKey = "sk-ant-fake-global-0000"

// Encryptor returns a throwaway encryptor.
func Encryptor(t testing.TB) *crypto.Encryptor {
	t.Helper()
	enc, err := crypto.NewEncryptor(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("encryptor: %v", err)
	}
	return enc
}

// Configure points llmkeys' process defaults at pool and enc for the
// test, and undoes it afterwards.
func Configure(t testing.TB, pool *pgxpool.Pool, enc *crypto.Encryptor) {
	t.Helper()
	llmkeys.Configure(pool, enc)
	t.Cleanup(func() {
		llmkeys.Wait()
		llmkeys.Configure(nil, nil)
		anthropic.SetKeyRejectedHook(nil)
		anthropic.SetKeyAcceptedHook(nil)
	})
}

// WatchUnstamped starts watching for model calls made on a context nobody
// stamped. Call the function it returns once the entry point under test
// has run: it fails the test if any such call was made since, naming the
// call sites this process has seen.
func WatchUnstamped(t testing.TB) (check func()) {
	t.Helper()
	before := anthropic.UnstampedCallCount()
	return func() {
		t.Helper()
		if n := anthropic.UnstampedCallCount() - before; n != 0 {
			t.Errorf("%d model call(s) went out on an unstamped context; unstamped call sites seen in this process: %v",
				n, anthropic.UnstampedCallSites())
		}
	}
}

// StoreKey saves key as the tenant's own Anthropic key, the way the setup
// form does (encrypted, with its suffix in the config), and drops the
// cache. createdBy is any user of the tenant.
func StoreKey(t testing.TB, pool *pgxpool.Pool, enc *crypto.Encryptor, tenantID, createdBy uuid.UUID, key string) {
	t.Helper()
	ctx := context.Background()
	ciphertext, err := enc.Encrypt(key)
	if err != nil {
		t.Fatalf("encrypting key: %v", err)
	}
	p, err := models.CreatePendingIntegration(ctx, pool, tenantID, createdBy, llmkeys.Provider, llmkeys.AuthType, nil, time.Minute)
	if err != nil {
		t.Fatalf("creating pending integration: %v", err)
	}
	if _, err := models.CompletePendingIntegration(ctx, pool, tenantID, p.ID, nil, &ciphertext, nil,
		map[string]any{llmkeys.ConfigKeySuffix: anthropic.KeySuffix(key)}); err != nil {
		t.Fatalf("storing key: %v", err)
	}
	llmkeys.Invalidate(tenantID)
}

// API is a stand-in for api.anthropic.com that records the key on every
// request. It answers a Messages call with a short text reply.
type API struct {
	mu   sync.Mutex
	keys []string
	// Reply, when set, is the text of every Messages reply.
	Reply    string
	rejected map[string]bool
	srv      *httptest.Server
}

// Reject makes the stand-in answer key the way Anthropic answers a revoked
// one: 401 authentication_error.
func (a *API) Reject(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rejected[key] = true
}

// NewAPI starts the stand-in; it stops with the test.
func NewAPI(t testing.TB) *API {
	t.Helper()
	a := &API{Reply: "ok", rejected: map[string]bool{}}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		a.mu.Lock()
		a.keys = append(a.keys, key)
		reply := a.Reply
		rejected := a.rejected[key]
		a.mu.Unlock()
		if rejected {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
			return
		}
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":` +
			strconv.Quote(reply) + `}]}`))
	}))
	t.Cleanup(a.srv.Close)
	return a
}

// Client returns a client on GlobalKey pointed at the stand-in.
func (a *API) Client() *anthropic.Client {
	return anthropic.NewClientAt(GlobalKey, a.srv.URL)
}

// Keys returns the key each request carried, in order.
func (a *API) Keys() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.keys...)
}

// WaitForKeys waits until n requests have arrived, for work that happens
// on another goroutine, and returns their keys.
func (a *API) WaitForKeys(t testing.TB, n int) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if keys := a.Keys(); len(keys) >= n {
			return keys
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("waited for %d model calls, saw %d", n, len(a.Keys()))
	return nil
}

// loopbackOnly passes requests to this machine through and refuses every
// other host.
type loopbackOnly struct {
	t    testing.TB
	next http.RoundTripper
}

func (l loopbackOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if host := r.URL.Hostname(); host != "127.0.0.1" && host != "localhost" && host != "::1" {
		l.t.Errorf("the code under test tried to reach %s; a test must not leave this machine", host)
		return nil, errors.New("llmkeystest: outside calls are refused in tests")
	}
	return l.next.RoundTrip(r)
}

// RefuseOutsideCalls makes every HTTP client that uses the default
// transport (Kit's Slack client does) fail a request to anywhere but this
// machine, and fail the test with it, for entry points that build their
// own Slack client from a stored token.
func RefuseOutsideCalls(t testing.TB) {
	t.Helper()
	prev := http.DefaultTransport
	http.DefaultTransport = loopbackOnly{t: t, next: prev}
	t.Cleanup(func() { http.DefaultTransport = prev })
}

// Tenant creates a throwaway workspace with one admin, removed with the
// test. withKey stores key as its own Anthropic key.
func Tenant(t testing.TB, pool *pgxpool.Pool, enc *crypto.Encryptor, key string, withKey bool) (*models.Tenant, *models.User) {
	t.Helper()
	ctx := context.Background()
	teamID := "T_keystamp_" + uuid.NewString()
	botToken, err := enc.Encrypt("xoxb-fake-not-a-token")
	if err != nil {
		t.Fatalf("encrypting bot token: %v", err)
	}
	tenant, err := models.UpsertTenant(ctx, pool, teamID, "Key Stamp", botToken,
		models.SanitizeSlug("keystamp-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		t.Fatalf("creating tenant: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tenant.ID) })
	user, err := models.GetOrCreateUser(ctx, pool, tenant.ID, "U_key_"+uuid.NewString()[:8], "Key Admin", "UTC")
	if err != nil {
		t.Fatalf("creating user: %v", err)
	}
	for _, role := range []string{models.RoleMember, models.RoleAdmin} {
		if _, err := models.GetOrCreateRole(ctx, pool, tenant.ID, role, role); err != nil {
			t.Fatalf("creating %s role: %v", role, err)
		}
		if err := models.AssignRole(ctx, pool, tenant.ID, user.ID, role); err != nil {
			t.Fatalf("assigning %s: %v", role, err)
		}
	}
	if withKey {
		StoreKey(t, pool, enc, tenant.ID, user.ID, key)
	}
	return tenant, user
}

// Entry is one way into Kit that ends in a model call.
type Entry struct {
	Name string
	// Run drives the entry point for tenant, from a context nobody has
	// stamped, against llm. It must make at least one model call.
	Run func(t *testing.T, llm *anthropic.Client, tenant *models.Tenant, user *models.User)
}

// CheckEntries drives each entry point for a tenant with its own key and
// one without, and fails if any model call used the wrong key or went
// out on a context nobody stamped. It is the run-time check that the
// tenant's key reaches an entry point's model calls: the call-site
// tripwire in llmkeys reads source, and misses a stamp that is removed
// from a path it believes is covered.
func CheckEntries(t *testing.T, pool *pgxpool.Pool, entries ...Entry) {
	t.Helper()
	const tenantKey = "sk-ant-fake-tenant-8383"
	enc := Encryptor(t)
	Configure(t, pool, enc)
	RefuseOutsideCalls(t)
	for _, e := range entries {
		t.Run(e.Name, func(t *testing.T) {
			api := NewAPI(t)
			keyed, keyedUser := Tenant(t, pool, enc, tenantKey, true)
			plain, plainUser := Tenant(t, pool, enc, tenantKey, false)
			noUnstamped := WatchUnstamped(t)

			e.Run(t, api.Client(), keyed, keyedUser)
			first := api.Keys()
			if len(first) == 0 {
				t.Fatal("the entry point made no model call for the tenant with a key: the check proves nothing")
			}
			for i, k := range first {
				if k != tenantKey {
					t.Errorf("model call %d for the tenant with its own key used %q, want its key", i+1, k)
				}
			}
			e.Run(t, api.Client(), plain, plainUser)
			rest := api.Keys()[len(first):]
			if len(rest) == 0 {
				t.Fatal("the entry point made no model call for the tenant without a key")
			}
			for i, k := range rest {
				if k != GlobalKey {
					t.Errorf("model call %d for the tenant without a key used %q, want the global key", i+1, k)
				}
			}
			noUnstamped()
		})
	}
}
