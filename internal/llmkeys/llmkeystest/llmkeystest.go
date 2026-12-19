// Package llmkeystest is for tests that need a tenant with its own
// Anthropic key and a stand-in for api.anthropic.com that shows which key
// each request used. Nothing in it is a real key or makes a live call.
package llmkeystest

import (
	"context"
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
		llmkeys.Configure(nil, nil)
		anthropic.SetKeyRejectedHook(nil)
	})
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
	Reply string
	srv   *httptest.Server
}

// NewAPI starts the stand-in; it stops with the test.
func NewAPI(t testing.TB) *API {
	t.Helper()
	a := &API{Reply: "ok"}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.keys = append(a.keys, r.Header.Get("x-api-key"))
		reply := a.Reply
		a.mu.Unlock()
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
