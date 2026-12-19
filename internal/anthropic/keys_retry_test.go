package anthropic_test

// How the retry loop (retry.go) and per-tenant keys (keys.go, cooldown.go)
// behave together. Each attempt of CreateMessage picks the key and checks
// its cooldown again, so what the loop may retry depends on whose key
// answered.

import (
	"context"
	"errors"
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

// A rejected key (401), a key that may not do this (403) and a resting
// key are returned at once: one request at most, and no wait.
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
	t.Run("CooldownError", func(t *testing.T) {
		api, c, waits := retryRig(t)
		ctx := anthropic.WithKey(context.Background(), uuid.New(), tenantAKey)
		api.setStatus(tenantAKey+" resting-model", http.StatusTooManyRequests)
		_, _ = c.CreateMessage(ctx, reqFor("resting-model")) // rests the key
		before, waitsBefore := api.calls(tenantAKey), len(waits())

		// Anthropic would take the key now; the cooldown still refuses it.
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

// A tenant key's first 429 starts its cooldown, so the loop's second
// attempt is refused locally with a CooldownError and the loop stops:
// Anthropic sees one request, not four.
func TestRetry_TenantKey429StopsAtItsCooldown(t *testing.T) {
	for _, after := range []string{"", "20"} {
		t.Run("retry-after "+after, func(t *testing.T) {
			api, c, waits := retryRig(t)
			api.retryAfter = after
			clock := time.Now()
			t.Cleanup(anthropic.SetNowForTest(func() time.Time { return clock }))
			api.setStatus(tenantAKey+" busy-model-"+after, http.StatusTooManyRequests)
			ctx := anthropic.WithKey(context.Background(), uuid.New(), tenantAKey)

			_, err := c.CreateMessage(ctx, reqFor("busy-model-"+after))
			var ce *anthropic.CooldownError
			if !errors.As(err, &ce) {
				t.Fatalf("err = %v, want the CooldownError from the second attempt", err)
			}
			if n := api.calls(tenantAKey); n != 1 {
				t.Errorf("tenant key reached the API %d times, want 1", n)
			}
			if got := len(waits()); got != 1 {
				t.Errorf("waits = %v, want exactly one before the refused attempt", waits())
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
		api, c, _ := retryRig(t)
		api.retryAfter = "3600"
		api.setStatus(tenantAKey+" far-model", http.StatusTooManyRequests)
		_, err := c.CreateMessage(anthropic.WithKey(context.Background(), uuid.New(), tenantAKey), reqFor("far-model"))
		var apiErr *anthropic.APIError
		if !errors.As(err, &apiErr) || apiErr.RetryAfter != time.Hour {
			t.Fatalf("err = %v, RetryAfter = %v; want 1h", err, retryAfterOf(apiErr))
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
