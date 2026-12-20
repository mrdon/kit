package anthropic_test

// How the retry loop (retry.go) and per-tenant keys (keys.go, cooldown.go)
// behave together. Each attempt of CreateMessage picks the key and checks
// its cooldown again, so what the loop may retry depends on whose key
// answered.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
)

// retryRig is a fake API, a client on it, and a retry loop that records
// its waits instead of sleeping.
func retryRig(t *testing.T) (*fakeAPI, *anthropic.Client, func() []time.Duration) {
	t.Helper()
	api := newFakeAPI(t)
	waits, restore := anthropic.SetSleepForTest()
	t.Cleanup(restore)
	return api, anthropic.NewClientAt(globalKey, api.srv.URL), waits
}

// A plain 429 or 529 *APIError is what the loop retries, and nothing
// else: a 500 goes straight back.
func TestRetry_OnlyPlain429And529AreRetried(t *testing.T) {
	cases := []struct {
		status    int
		wantCalls int
	}{
		{http.StatusTooManyRequests, 4},
		{529, 4},
		{http.StatusInternalServerError, 1},
		{http.StatusBadRequest, 1},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			api, c, waits := retryRig(t)
			api.setStatus(globalKey, tc.status)
			_, err := c.CreateMessage(anthropic.WithGlobalKey(context.Background()), req())
			var apiErr *anthropic.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
				t.Fatalf("err = %v, want the API's %d", err, tc.status)
			}
			if n := api.calls(globalKey); n != tc.wantCalls {
				t.Errorf("API calls = %d, want %d", n, tc.wantCalls)
			}
			if got := len(waits()); got != tc.wantCalls-1 {
				t.Errorf("waits = %d, want %d", got, tc.wantCalls-1)
			}
		})
	}
}

// A rejected key (401), a key that may not do this (403) and a key whose
// rest is longer than the caller may wait are returned at once: one
// request at most, and no wait.
func TestRetry_KeyErrorsAreNeverRetried(t *testing.T) {
	t.Run("401 KeyRejectedError", func(t *testing.T) {
		api, c, waits := retryRig(t)
		api.setStatus(tenantAKey, http.StatusUnauthorized)
		_, err := c.CreateMessage(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), req())
		var rej *anthropic.KeyRejectedError
		if !errors.As(err, &rej) {
			t.Fatalf("err = %v, want KeyRejectedError", err)
		}
		if api.calls(tenantAKey) != 1 || len(waits()) != 0 {
			t.Errorf("calls = %d, waits = %v; want one call and no wait", api.calls(tenantAKey), waits())
		}
	})
	t.Run("403 KeyPermissionError", func(t *testing.T) {
		api, c, waits := retryRig(t)
		api.setStatus(tenantAKey, http.StatusForbidden)
		_, err := c.CreateMessage(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), req())
		var perm *anthropic.KeyPermissionError
		if !errors.As(err, &perm) {
			t.Fatalf("err = %v, want KeyPermissionError", err)
		}
		if api.calls(tenantAKey) != 1 || len(waits()) != 0 {
			t.Errorf("calls = %d, waits = %v; want one call and no wait", api.calls(tenantAKey), waits())
		}
	})
	t.Run("CooldownError past the budget", func(t *testing.T) {
		api, c, waits := retryRig(t)
		api.retryAfter = "30"
		ctx := anthropic.WithRetryBudget(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), anthropic.InteractiveRetryBudget)
		api.setStatus(tenantAKey+" resting-model", http.StatusTooManyRequests)
		_, _ = c.CreateMessage(ctx, reqFor("resting-model")) // rests the key
		before, waitsBefore := api.calls(tenantAKey), len(waits())

		// Anthropic would take the key now; the rest is longer than this
		// caller may wait, so it is refused without a request or a sleep.
		api.setStatus(tenantAKey+" resting-model", 0)
		_, err := c.CreateMessage(ctx, reqFor("resting-model"))
		if !anthropic.IsCoolingDown(err) {
			t.Fatalf("err = %v, want a CooldownError", err)
		}
		if api.calls(tenantAKey) != before || len(waits()) != waitsBefore {
			t.Errorf("a resting key was retried: calls %d -> %d, waits %d -> %d",
				before, api.calls(tenantAKey), waitsBefore, len(waits()))
		}
	})
}

// headerCase is one way a 429 can say how long to wait.
type headerCase struct {
	name string
	// header is the Retry-After value; "" sends none.
	header string
	// tenantWait is how long the loop waits on a tenant's key (the rest
	// the 429 started) and globalWait on the global key (the header, or
	// the first backoff).
	tenantWait, globalWait time.Duration
}

func headerCases(now time.Time) []headerCase {
	return []headerCase{
		{"no Retry-After", "", 10 * time.Second, 2 * time.Second},
		{"Retry-After: 0", "0", time.Second, 2 * time.Second},
		{"Retry-After: 0.5", "0.5", time.Second, 500 * time.Millisecond},
		{"Retry-After: 1", "1", time.Second, time.Second},
		{"Retry-After: 5", "5", 5 * time.Second, 5 * time.Second},
		{"Retry-After: a date already past", now.Add(-time.Hour).UTC().Format(http.TimeFormat), time.Second, 2 * time.Second},
		{"Retry-After: 20", "20", 20 * time.Second, 20 * time.Second},
	}
}

// One 429 and then Anthropic would accept. Whatever the header says and
// whichever key answered, the call waits once and succeeds on its second
// request, unless the wait is more than the caller's budget, in which
// case it fails at once, having slept for nothing.
//
// Before the loop knew about cooldowns, a tenant's key slept the header's
// wait (or a 2 s backoff) and was then refused by its own rest whenever
// the rest was longer: no header, "0" and "0.5" all failed after sleeping.
func TestRetry_One429ThenOK_WaitsOnceAndSucceeds(t *testing.T) {
	clock := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, hc := range headerCases(clock) {
		for _, who := range []string{"tenant", "global"} {
			for _, interactive := range []bool{false, true} {
				name := fmt.Sprintf("%s/%s/interactive=%v", hc.name, who, interactive)
				t.Run(name, func(t *testing.T) {
					api, c, waits := retryRig(t)
					t.Cleanup(anthropic.SetNowForTest(func() time.Time { return clock }))
					api.retryAfter = hc.header
					ctx, key, wait := anthropic.WithGlobalKey(context.Background()), globalKey, hc.globalWait
					if who == "tenant" {
						ctx, key, wait = anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), tenantAKey, hc.tenantWait
					}
					if interactive {
						ctx = anthropic.WithRetryBudget(ctx, anthropic.InteractiveRetryBudget)
					}
					api.then(key, http.StatusTooManyRequests, 0)

					_, err := c.CreateMessage(ctx, reqFor("model "+name))
					if interactive && wait > anthropic.InteractiveRetryBudget {
						if err == nil || api.calls(key) != 1 || len(waits()) != 0 {
							t.Fatalf("a %v wait is past the budget: err = %v, calls = %d, waits = %v; want an error at once, one call, no sleep",
								wait, err, api.calls(key), waits())
						}
						if who == "tenant" {
							if left, ok := anthropic.RetryAfter(err); !ok || left != wait {
								t.Errorf("RetryAfter = %v, %v; want the %v rest", left, ok, wait)
							}
						} else if !anthropic.IsRateLimit(err) {
							t.Errorf("err = %v, want Anthropic's 429", err)
						}
						return
					}
					if err != nil {
						t.Fatalf("err = %v after %d call(s) and waits %v; want success on the second call", err, api.calls(key), waits())
					}
					if n := api.calls(key); n != 2 {
						t.Errorf("calls = %d, want 2", n)
					}
					if got := waits(); len(got) != 1 || got[0] != wait {
						t.Errorf("waits = %v, want one of %v", got, wait)
					}
				})
			}
		}
	}
}

// A tenant's key that keeps answering 429 gets the same bounded retries
// as the global key, each one a real request after its rest: the fake
// sleep moves the clock the cooldown reads, as real sleeping does.
func TestRetry_TenantKey429ForeverGetsBoundedRealRetries(t *testing.T) {
	for _, after := range []string{"", "20"} {
		t.Run("retry-after "+after, func(t *testing.T) {
			api, c, waits := retryRig(t)
			api.retryAfter = after
			clock := time.Now()
			t.Cleanup(anthropic.SetNowForTest(func() time.Time { return clock }))
			api.setStatus(tenantAKey+" busy-model-"+after, http.StatusTooManyRequests)
			ctx := anthropic.WithKey(context.Background(), uuid.New(), tenantAKey)
			rest := 10 * time.Second
			if after != "" {
				rest = 20 * time.Second
			}

			_, err := c.CreateMessage(ctx, reqFor("busy-model-"+after))
			var ce *anthropic.CooldownError
			if !errors.As(err, &ce) {
				t.Fatalf("err = %v, want the CooldownError the last 429 left", err)
			}
			if left, _ := anthropic.RetryAfter(err); left != rest {
				t.Errorf("RetryAfter = %v, want the %v rest the last 429 started", left, rest)
			}
			if n := api.calls(tenantAKey); n != 4 {
				t.Errorf("tenant key reached the API %d times, want 4 (one try, three retries)", n)
			}
			got := waits()
			if len(got) != 3 || got[0] != rest || got[1] != rest || got[2] != rest {
				t.Errorf("waits = %v, want three of %v", got, rest)
			}

			// The same call with a person waiting gives up at once.
			before := api.calls(tenantAKey)
			_, err = c.CreateMessage(anthropic.WithRetryBudget(ctx, 5*time.Second), reqFor("busy-model-"+after))
			if !anthropic.IsCoolingDown(err) || api.calls(tenantAKey) != before || len(waits()) != 3 {
				t.Errorf("under a 5s budget: err = %v, calls %d -> %d, waits %v; want the cooldown at once",
					err, before, api.calls(tenantAKey), waits())
			}
		})
	}
}

// The global key has no local cooldown, so its 429 gets the loop's
// bounded retries, every one of them a real request.
func TestRetry_GlobalKey429GetsBoundedRetriesAndNoCooldown(t *testing.T) {
	api, c, waits := retryRig(t)
	api.retryAfter = "3"
	api.setStatus(globalKey+" busy-model", http.StatusTooManyRequests)
	ctx := anthropic.WithGlobalKey(context.Background())

	_, err := c.CreateMessage(ctx, reqFor("busy-model"))
	if !anthropic.IsRateLimit(err) || anthropic.IsCoolingDown(err) {
		t.Fatalf("err = %v, want Anthropic's own 429 and no cooldown", err)
	}
	if n := api.calls(globalKey); n != 4 {
		t.Errorf("global key reached the API %d times, want 4 (one try, three retries)", n)
	}
	want := []time.Duration{3 * time.Second, 3 * time.Second, 3 * time.Second}
	got := waits()
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("waits = %v, want %v", got, want)
	}

	// Once Anthropic relents, the next attempt goes through.
	api.setStatus(globalKey+" busy-model", 0)
	if _, err := c.CreateMessage(ctx, reqFor("busy-model")); err != nil {
		t.Fatalf("after the 429s stopped: %v", err)
	}
}

// The error built in keyFailure carries the retry-after, whichever key
// answered and whatever keyFailure wrapped it in.
func TestRetry_RetryAfterIsSetOnErrorsFromKeyFailure(t *testing.T) {
	t.Run("global key 429", func(t *testing.T) {
		api, c, _ := retryRig(t)
		api.retryAfter = "3600" // too long to retry: the first error comes back
		api.setStatus(globalKey, http.StatusTooManyRequests)
		_, err := c.CreateMessage(anthropic.WithGlobalKey(context.Background()), req())
		var apiErr *anthropic.APIError
		if !errors.As(err, &apiErr) || apiErr.RetryAfter != time.Hour {
			t.Fatalf("err = %v, RetryAfter = %v; want 1h", err, retryAfterOf(apiErr))
		}
	})
	t.Run("tenant key 429", func(t *testing.T) {
		// A tenant's key rests instead (bounded at five minutes), and the
		// error says for how long.
		api, c, waits := retryRig(t)
		api.retryAfter = "3600"
		api.setStatus(tenantAKey+" far-model", http.StatusTooManyRequests)
		_, err := c.CreateMessage(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), reqFor("far-model"))
		left, ok := anthropic.RetryAfter(err)
		if !ok || left < 4*time.Minute || left > 5*time.Minute {
			t.Fatalf("err = %v, RetryAfter = %v, %v; want a cooldown of about 5m", err, left, ok)
		}
		if api.calls(tenantAKey) != 1 || len(waits()) != 0 {
			t.Errorf("calls = %d, waits = %v; want one call and no sleep", api.calls(tenantAKey), waits())
		}
	})
	t.Run("tenant key 403, wrapped", func(t *testing.T) {
		api, c, _ := retryRig(t)
		api.retryAfter = "9"
		api.setStatus(tenantAKey, http.StatusForbidden)
		_, err := c.CreateMessage(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), req())
		var perm *anthropic.KeyPermissionError
		if !errors.As(err, &perm) || perm.API.RetryAfter != 9*time.Second {
			t.Fatalf("err = %v, want a KeyPermissionError whose APIError has RetryAfter 9s", err)
		}
	})
}

func retryAfterOf(e *anthropic.APIError) time.Duration {
	if e == nil {
		return 0
	}
	return e.RetryAfter
}
