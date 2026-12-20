package anthropic_test

// External test package on purpose: the unstamped-call warning names the
// first caller outside package anthropic, which for these tests must be
// the test function itself.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	mu     sync.Mutex
	seen   []string       // "<path> <key>"
	status map[string]int // by key, or by "key model"
	// script, by key, is the statuses for that key's next calls in turn
	// (0 means accept); once it runs out, status applies.
	script     map[string][]int
	errType    string // overrides the error type that goes with the status
	retryAfter string
	srv        *httptest.Server
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{status: map[string]int{}, script: map[string][]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		var body struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.seen = append(f.seen, r.URL.Path+" "+key)
		status := f.status[key]
		if s, ok := f.status[key+" "+body.Model]; ok {
			status = s
		}
		if next := f.script[key]; len(next) > 0 {
			status, f.script[key] = next[0], next[1:]
		}
		retry, errType := f.retryAfter, f.errType
		f.mu.Unlock()
		if status != 0 {
			if retry != "" {
				w.Header().Set("Retry-After", retry)
			}
			if errType == "" {
				errType = map[int]string{401: "authentication_error", 403: "permission_error", 429: "rate_limit_error"}[status]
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

// then scripts the statuses of a key's next calls.
func (f *fakeAPI) then(key string, statuses ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script[key] = statuses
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

func req() *anthropic.Request { return reqFor("m") }

func reqFor(model string) *anthropic.Request {
	return &anthropic.Request{Model: model, MaxTokens: 1, Messages: []anthropic.Message{{Role: "user"}}}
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

// A 429 on one tenant's key rests that key, for that model only. Other
// models on the same key, other tenants and the global key carry on.
func TestRateLimit_CoolsDownOnlyThatTenantKeyAndModel(t *testing.T) {
	api := newFakeAPI(t)
	api.retryAfter = "30"
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	// A second client, as Kit has: the cooldown is per key, not per client.
	c2 := anthropic.NewClientAt(globalKey, api.srv.URL)
	clock := time.Now()
	t.Cleanup(anthropic.SetNowForTest(func() time.Time { return clock }))

	// A person is waiting on tenant A's calls, so a 30 s rest is more
	// than they may wait: the call ends at once with the cooldown.
	ctxA := anthropic.WithRetryBudget(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), anthropic.InteractiveRetryBudget)
	ctxB := anthropic.WithKey(context.Background(), uuid.New(), tenantBKey)
	ctxG := anthropic.WithGlobalKey(context.Background())

	waits, restore := anthropic.SetSleepForTest()
	t.Cleanup(restore)
	api.setStatus(tenantAKey+" big-model", http.StatusTooManyRequests)
	_, err := c.CreateMessage(ctxA, reqFor("big-model"))
	var apiErr *anthropic.APIError
	if !anthropic.IsCoolingDown(err) || errors.As(err, &apiErr) || anthropic.IsRateLimit(err) {
		t.Fatalf("first call: err = %v, want the cooldown its 429 started", err)
	}
	if n := api.calls(tenantAKey); n != 1 {
		t.Fatalf("first call reached the API %d times, want 1", n)
	}
	if w := waits(); len(w) != 0 {
		t.Errorf("waits = %v, want none: a rest that does not fit the budget is not slept on", w)
	}

	// Anthropic would accept the key again, but it is resting: the call is
	// refused locally, on either client, without a request.
	api.setStatus(tenantAKey+" big-model", 0)
	for _, cl := range []*anthropic.Client{c, c2} {
		_, err = cl.CreateMessage(ctxA, reqFor("big-model"))
		var ce *anthropic.CooldownError
		if !errors.As(err, &ce) || !anthropic.IsCoolingDown(err) {
			t.Fatalf("cooling call: err = %v, want a CooldownError", err)
		}
		// A retry loop retries 429s and must leave a cooldown alone,
		// whether it recognises a 429 by *APIError or by IsRateLimit.
		if errors.As(err, &apiErr) || anthropic.IsRateLimit(err) {
			t.Fatalf("a CooldownError must not look like a 429 from the API, or a retry loop would spin on it: %v", err)
		}
		if wait, ok := anthropic.RetryAfter(err); !ok || wait != 30*time.Second {
			t.Errorf("RetryAfter = %v, %v; want 30s", wait, ok)
		}
		if strings.Contains(err.Error(), tenantAKey) {
			t.Error("the cooldown error leaked the key")
		}
	}
	if n := api.calls(tenantAKey); n != 1 {
		t.Fatalf("tenant A's key reached the API %d times while cooling, want 1", n)
	}

	// The same key on another model, another tenant's key and the global
	// key are untouched.
	if _, err := c.CreateMessage(ctxA, reqFor("small-model")); err != nil {
		t.Fatalf("tenant A on another model during the cooldown: %v", err)
	}
	if _, err := c.CreateMessage(ctxB, reqFor("big-model")); err != nil {
		t.Fatalf("tenant B during A's cooldown: %v", err)
	}
	if _, err := c.CreateMessage(ctxG, reqFor("big-model")); err != nil {
		t.Fatalf("global key during A's cooldown: %v", err)
	}

	clock = clock.Add(31 * time.Second)
	if _, err := c.CreateMessage(ctxA, reqFor("big-model")); err != nil {
		t.Fatalf("after the cooldown: %v", err)
	}
}

// The global key is shared by every tenant without its own, so one 429 on
// it must not park it locally: with an hour-long retry-after on one model,
// the next call still goes to Anthropic, for that model, another model,
// and a tenant's key. (From the P4 review's probe.)
func TestRateLimit_GlobalKeyIsNeverParkedLocally(t *testing.T) {
	api := newFakeAPI(t)
	api.retryAfter = "3600"
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	ctxG := anthropic.WithGlobalKey(context.Background())

	api.setStatus(globalKey+" big-model", http.StatusTooManyRequests)
	for range 2 {
		_, err := c.CreateMessage(ctxG, reqFor("big-model"))
		var apiErr *anthropic.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("err = %v, want Anthropic's own 429 each time", err)
		}
		if _, ok := anthropic.RetryAfter(err); ok {
			t.Fatalf("the global key was put in a local cooldown: %v", err)
		}
	}
	if n := api.calls(globalKey); n != 2 {
		t.Fatalf("global key reached the API %d times, want 2 (no local cooldown)", n)
	}
	if _, err := c.CreateMessage(anthropic.WithGlobalKey(context.Background()), reqFor("small-model")); err != nil {
		t.Fatalf("global key on another model after a 429: %v", err)
	}
	if n := api.calls(globalKey); n != 3 {
		t.Fatalf("the other-model call did not reach the API (%d calls)", n)
	}
	if _, err := c.CreateMessage(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), reqFor("big-model")); err != nil {
		t.Fatalf("tenant key after a global 429: %v", err)
	}
	// An unstamped call uses the global key and is not parked either.
	api.setStatus(globalKey+" big-model", 0)
	if _, err := c.CreateMessage(context.Background(), reqFor("big-model")); err != nil {
		t.Fatalf("unstamped call after a global 429: %v", err)
	}
}

// Only a 401 authentication_error means the key itself is dead.
func TestRejectedTenantKey_FailsAndNeverFallsBackToGlobal(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	api.setStatus(tenantAKey, http.StatusUnauthorized)
	var got []anthropic.KeyRejection
	anthropic.SetKeyRejectedHook(func(_ context.Context, r anthropic.KeyRejection) { got = append(got, r) })
	t.Cleanup(func() { anthropic.SetKeyRejectedHook(nil) })

	tenant := uuid.New()
	_, err := c.CreateMessage(anthropic.WithKey(context.Background(), tenant, tenantAKey), req())
	var rej *anthropic.KeyRejectedError
	if !errors.As(err, &rej) {
		t.Fatalf("err = %v, want KeyRejectedError", err)
	}
	if rej.Key.TenantID != tenant || rej.Key.Suffix != "1111" || rej.API.StatusCode != http.StatusUnauthorized {
		t.Errorf("rejection = %+v", rej)
	}
	if anthropic.IsRateLimit(err) {
		t.Error("a rejection must not look like a rate limit (a retry loop would retry it)")
	}
	if strings.Contains(err.Error(), tenantAKey) {
		t.Error("the error leaked the key")
	}
	if api.calls(globalKey) != 0 {
		t.Fatalf("the call fell back to the global key: %v", api.seen)
	}
	if len(got) != 1 || got[0].Key.TenantID != tenant || got[0].Status != http.StatusUnauthorized {
		t.Errorf("hook calls = %+v, want one for this tenant", got)
	}
}

// A 403 (the key may not use this model) and a 401 that isn't an
// authentication_error fail the call but say nothing about the key.
func TestTenantKey_OtherRefusalsFailTheCallWithoutMarkingTheKey(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		errType string
	}{
		{"403 permission_error", http.StatusForbidden, ""},
		{"403 with no error body", http.StatusForbidden, "x\"}"},
		{"401 of another type", http.StatusUnauthorized, "some_proxy_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI(t)
			api.errType = tc.errType
			c := anthropic.NewClientAt(globalKey, api.srv.URL)
			api.setStatus(tenantAKey+" big-model", tc.status)
			hooked := false
			anthropic.SetKeyRejectedHook(func(context.Context, anthropic.KeyRejection) { hooked = true })
			t.Cleanup(func() { anthropic.SetKeyRejectedHook(nil) })
			ctx := anthropic.WithKey(context.Background(), uuid.New(), tenantAKey)

			_, err := c.CreateMessage(ctx, reqFor("big-model"))
			var rej *anthropic.KeyRejectedError
			var apiErr *anthropic.APIError
			if errors.As(err, &rej) || !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
				t.Fatalf("err = %v, want a %d that is not a key rejection", err, tc.status)
			}
			if hooked {
				t.Error("the key was reported rejected")
			}
			if tc.status == http.StatusForbidden {
				var perm *anthropic.KeyPermissionError
				if !errors.As(err, &perm) || perm.Model != "big-model" || !strings.Contains(err.Error(), "1111") {
					t.Errorf("a 403 should say which key and model were refused: %v", err)
				}
			}
			if strings.Contains(err.Error(), tenantAKey) {
				t.Error("the error leaked the key")
			}
			if api.calls(globalKey) != 0 {
				t.Fatal("the call fell back to the global key")
			}
			// The key still works for what it is allowed to do.
			if _, err := c.CreateMessage(ctx, reqFor("small-model")); err != nil {
				t.Fatalf("the same key on another model: %v", err)
			}
		})
	}
}

// Every successful call on a tenant's key is reported, so a stale
// "rejected" mark can be cleared; calls on the global key are not.
func TestAcceptedHook_FiresForTenantKeysOnly(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	var got []anthropic.KeyInfo
	anthropic.SetKeyAcceptedHook(func(_ context.Context, k anthropic.KeyInfo) { got = append(got, k) })
	t.Cleanup(func() { anthropic.SetKeyAcceptedHook(nil) })
	tenant := uuid.New()

	if _, err := c.CreateMessage(anthropic.WithGlobalKey(context.Background()), req()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateMessage(anthropic.WithKey(context.Background(), tenant, tenantAKey), req()); err != nil {
		t.Fatal(err)
	}
	api.setStatus(tenantAKey, http.StatusInternalServerError)
	_, _ = c.CreateMessage(anthropic.WithKey(context.Background(), tenant, tenantAKey), req())

	want := anthropic.KeyInfo{Source: anthropic.KeySourceTenant, Suffix: "1111", TenantID: tenant}
	if len(got) != 1 || got[0] != want {
		t.Errorf("accepted hook calls = %+v, want exactly %+v", got, want)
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
