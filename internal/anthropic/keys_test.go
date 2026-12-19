package anthropic_test

// External test package on purpose: the unstamped-call warning names the
// first caller outside package anthropic, which for these tests must be
// the test function itself.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
)

const (
	globalKey  = "sk-ant-fake-global-0000"
	tenantAKey = "sk-ant-fake-tenant-a-1111"
	tenantBKey = "sk-ant-fake-tenant-b-2222"
)

// fakeAPI stands in for api.anthropic.com. It records the key on every
// request and answers by key: 200 unless a status is set for it.
type fakeAPI struct {
	mu         sync.Mutex
	seen       []string // "<path> <key>"
	status     map[string]int
	retryAfter string
	srv        *httptest.Server
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{status: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		f.mu.Lock()
		f.seen = append(f.seen, r.URL.Path+" "+key)
		status := f.status[key]
		retry := f.retryAfter
		f.mu.Unlock()
		if status != 0 {
			if retry != "" {
				w.Header().Set("Retry-After", retry)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"some_error","message":"refused"}}`))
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
	for _, s := range f.seen {
		if strings.HasSuffix(s, " "+key) {
			n++
		}
	}
	return n
}

func req() *anthropic.Request {
	return &anthropic.Request{Model: "m", MaxTokens: 1, Messages: []anthropic.Message{{Role: "user"}}}
}

// captureLogs routes slog to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestCreateMessage_KeyOnContextOverridesGlobal(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	tenant := uuid.New()

	tctx := anthropic.WithKey(context.Background(), tenant, tenantAKey)
	if _, err := c.CreateMessage(tctx, req()); err != nil {
		t.Fatalf("tenant call: %v", err)
	}
	if _, err := c.CreateMessage(anthropic.WithGlobalKey(context.Background()), req()); err != nil {
		t.Fatalf("global call: %v", err)
	}
	if api.calls(tenantAKey) != 1 || api.calls(globalKey) != 1 {
		t.Fatalf("keys seen = %v, want one tenant and one global", api.seen)
	}

	info := c.KeyInfo(tctx)
	if info.Source != anthropic.KeySourceTenant || info.Suffix != "1111" || info.TenantID != tenant {
		t.Errorf("tenant KeyInfo = %+v", info)
	}
	if g := c.KeyInfo(context.Background()); g.Source != anthropic.KeySourceGlobal || g.Suffix != "0000" {
		t.Errorf("global KeyInfo = %+v", g)
	}
}

func unstampedFromSiteA(c *anthropic.Client) { _, _ = c.CreateMessage(context.Background(), req()) }
func unstampedFromSiteB(c *anthropic.Client) { _, _ = c.CreateMessage(context.Background(), req()) }

func TestUnstampedCall_UsesGlobalKeyAndWarnsOncePerCallSite(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	anthropic.ResetUnstampedCallSites()
	t.Cleanup(anthropic.ResetUnstampedCallSites)
	logs := captureLogs(t)

	for range 5 {
		unstampedFromSiteA(c)
	}
	if n := strings.Count(logs.String(), "no tenant key stamp"); n != 1 {
		t.Fatalf("five calls from one site logged %d warnings, want 1:\n%s", n, logs)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "unstampedFromSiteA") {
		t.Errorf("warning should be WARN level and name the call site:\n%s", logs)
	}
	unstampedFromSiteB(c)
	if n := strings.Count(logs.String(), "no tenant key stamp"); n != 2 {
		t.Fatalf("a second site should warn once more, got %d:\n%s", n, logs)
	}
	if api.calls(globalKey) != 6 {
		t.Errorf("unstamped calls should all use the global key, saw %v", api.seen)
	}
	if sites := anthropic.UnstampedCallSites(); len(sites) != 2 {
		t.Errorf("UnstampedCallSites = %v, want 2 sites", sites)
	}
	if strings.Contains(logs.String(), globalKey) {
		t.Error("the warning leaked the key")
	}
}

func TestStampedAndResolverCalls_DoNotWarn(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	anthropic.ResetUnstampedCallSites()
	logs := captureLogs(t)
	o, s, h := anthropic.ModelOpus(), anthropic.ModelSonnet(), anthropic.ModelHaiku()
	t.Cleanup(func() { anthropic.SetModels(o, s, h) })

	if _, err := c.CreateMessage(anthropic.WithGlobalKey(context.Background()), req()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateMessage(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), req()); err != nil {
		t.Fatal(err)
	}
	// The model resolver is deliberately on the global key, even when the
	// ctx it is handed carries a tenant's.
	if err := c.ResolveLatest(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey)); err != nil {
		t.Fatal(err)
	}
	if err := c.ResolveLatest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "no tenant key stamp") {
		t.Fatalf("stamped calls and the resolver must not warn:\n%s", logs)
	}
	if got := anthropic.UnstampedCallSites(); len(got) != 0 {
		t.Fatalf("UnstampedCallSites = %v, want none", got)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	models := 0
	for _, s := range api.seen {
		if strings.HasPrefix(s, "/v1/models ") {
			models++
			if s != "/v1/models "+globalKey {
				t.Errorf("resolver used %q, want the global key", s)
			}
		}
	}
	if models != 2 {
		t.Errorf("resolver calls = %d, want 2", models)
	}
}

func TestWithKeyError_FailsInsteadOfFallingBack(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	boom := errors.New("database is down")
	_, err := c.CreateMessage(anthropic.WithKeyError(context.Background(), uuid.New(), boom), req())
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap the lookup failure", err)
	}
	if len(api.seen) != 0 {
		t.Fatalf("no request should go out, saw %v", api.seen)
	}
}

func TestRateLimit_CoolsDownOnlyThatKey(t *testing.T) {
	api := newFakeAPI(t)
	api.retryAfter = "30"
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	// A second client, as Kit has: the cooldown is per key, not per client.
	c2 := anthropic.NewClientAt(globalKey, api.srv.URL)
	clock := time.Now()
	t.Cleanup(anthropic.SetNowForTest(func() time.Time { return clock }))

	ctxA := anthropic.WithKey(context.Background(), uuid.New(), tenantAKey)
	ctxB := anthropic.WithKey(context.Background(), uuid.New(), tenantBKey)
	ctxG := anthropic.WithGlobalKey(context.Background())

	api.setStatus(tenantAKey, http.StatusTooManyRequests)
	_, err := c.CreateMessage(ctxA, req())
	if !anthropic.IsRateLimit(err) {
		t.Fatalf("first call: err = %v, want a 429", err)
	}
	if _, ok := anthropic.RetryAfter(err); ok {
		t.Error("the 429 from the API itself is not a cooldown error")
	}

	// Anthropic would accept the key again, but it is resting: the call is
	// refused locally, on either client, without a request.
	api.setStatus(tenantAKey, 0)
	for _, cl := range []*anthropic.Client{c, c2} {
		_, err = cl.CreateMessage(ctxA, req())
		var ce *anthropic.CooldownError
		if !errors.As(err, &ce) || !anthropic.IsRateLimit(err) {
			t.Fatalf("cooling call: err = %v, want a CooldownError that is a rate limit", err)
		}
		if wait, ok := anthropic.RetryAfter(err); !ok || wait != 30*time.Second {
			t.Errorf("RetryAfter = %v, %v; want 30s", wait, ok)
		}
	}
	if n := api.calls(tenantAKey); n != 1 {
		t.Fatalf("tenant A's key reached the API %d times while cooling, want 1", n)
	}

	// Another tenant's key and the global key are untouched.
	if _, err := c.CreateMessage(ctxB, req()); err != nil {
		t.Fatalf("tenant B during A's cooldown: %v", err)
	}
	if _, err := c.CreateMessage(ctxG, req()); err != nil {
		t.Fatalf("global key during A's cooldown: %v", err)
	}

	clock = clock.Add(31 * time.Second)
	if _, err := c.CreateMessage(ctxA, req()); err != nil {
		t.Fatalf("after the cooldown: %v", err)
	}
	if n := api.calls(tenantAKey); n != 2 {
		t.Fatalf("tenant A's key reached the API %d times, want 2", n)
	}
}

func TestRateLimit_GlobalKeyCooldownLeavesTenantKeysAlone(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	api.setStatus(globalKey, http.StatusTooManyRequests)
	ctxG := anthropic.WithGlobalKey(context.Background())
	if _, err := c.CreateMessage(ctxG, req()); !anthropic.IsRateLimit(err) {
		t.Fatalf("err = %v, want 429", err)
	}
	if _, err := c.CreateMessage(ctxG, req()); !anthropic.IsRateLimit(err) {
		t.Fatalf("err = %v, want the cooldown", err)
	}
	if api.calls(globalKey) != 1 {
		t.Fatalf("global key reached the API %d times, want 1", api.calls(globalKey))
	}
	if _, err := c.CreateMessage(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), req()); err != nil {
		t.Fatalf("tenant key during the global cooldown: %v", err)
	}
}

func TestRejectedTenantKey_FailsAndNeverFallsBackToGlobal(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			api := newFakeAPI(t)
			c := anthropic.NewClientAt(globalKey, api.srv.URL)
			api.setStatus(tenantAKey, status)
			var got []anthropic.KeyRejection
			anthropic.SetKeyRejectedHook(func(_ context.Context, r anthropic.KeyRejection) { got = append(got, r) })
			t.Cleanup(func() { anthropic.SetKeyRejectedHook(nil) })

			tenant := uuid.New()
			_, err := c.CreateMessage(anthropic.WithKey(context.Background(), tenant, tenantAKey), req())
			var rej *anthropic.KeyRejectedError
			if !errors.As(err, &rej) {
				t.Fatalf("err = %v, want KeyRejectedError", err)
			}
			if rej.Key.TenantID != tenant || rej.Key.Suffix != "1111" || rej.API.StatusCode != status {
				t.Errorf("rejection = %+v", rej)
			}
			if strings.Contains(err.Error(), tenantAKey) {
				t.Error("the error leaked the key")
			}
			if api.calls(globalKey) != 0 {
				t.Fatalf("the call fell back to the global key: %v", api.seen)
			}
			if len(got) != 1 || got[0].Key.TenantID != tenant || got[0].Status != status {
				t.Errorf("hook calls = %+v, want one for this tenant", got)
			}
		})
	}
}

func TestRejectedGlobalKey_IsAPlainAPIError(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	api.setStatus(globalKey, http.StatusUnauthorized)
	called := false
	anthropic.SetKeyRejectedHook(func(context.Context, anthropic.KeyRejection) { called = true })
	t.Cleanup(func() { anthropic.SetKeyRejectedHook(nil) })

	_, err := c.CreateMessage(anthropic.WithGlobalKey(context.Background()), req())
	var rej *anthropic.KeyRejectedError
	var apiErr *anthropic.APIError
	if errors.As(err, &rej) || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("err = %v, want a plain 401 APIError", err)
	}
	if called {
		t.Error("the tenant hook fired for the global key")
	}
}

func TestCheckKey_UsesTheGivenKeyAgainstTheClientBaseURL(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	if err := c.CheckKey(context.Background(), tenantAKey); err != nil {
		t.Fatalf("good key: %v", err)
	}
	api.setStatus(tenantBKey, http.StatusUnauthorized)
	err := c.CheckKey(context.Background(), tenantBKey)
	var apiErr *anthropic.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad key: err = %v, want a 401", err)
	}
	if api.calls(globalKey) != 0 {
		t.Errorf("CheckKey must not use the global key: %v", api.seen)
	}
}

func TestKeyStamp_NeverPrintsTheSecret(t *testing.T) {
	ctx := anthropic.WithKey(context.Background(), uuid.New(), tenantAKey)
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		if out := fmt.Sprintf(f, ctx); strings.Contains(out, tenantAKey) {
			t.Errorf("%s of a stamped context leaked the key: %s", f, out)
		}
	}
	if anthropic.KeySuffix(tenantAKey) != "1111" || anthropic.KeySuffix("abc") != "" {
		t.Error("KeySuffix should be the last four characters, and empty for a too-short key")
	}
}
