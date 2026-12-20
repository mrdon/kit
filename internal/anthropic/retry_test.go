package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeSleep swaps the retry loop's wait for one that records what it was
// asked to wait and returns at once.
func fakeSleep(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	orig := sleepFn
	sleepFn = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	t.Cleanup(func() { sleepFn = orig })
	return &waits
}

// apiStub answers with each status in turn, then 200. after is the
// retry-after header sent with the non-200 answers ("" for none).
func apiStub(t *testing.T, after string, statuses ...int) (*Client, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := int(calls.Add(1))
		if n <= len(statuses) {
			if after != "" {
				w.Header().Set("Retry-After", after)
			}
			w.WriteHeader(statuses[n-1])
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(Response{Type: "message", StopReason: "end_turn",
			Content: []Content{{Type: "text", Text: "ok"}}})
	}))
	t.Cleanup(srv.Close)
	return NewClientAt("test-key", srv.URL), &calls
}

func ask(c *Client) (*Response, error) {
	return c.CreateMessage(context.Background(), &Request{Model: "m", MaxTokens: 1})
}

func TestCreateMessage_Retries429HonouringRetryAfter(t *testing.T) {
	waits := fakeSleep(t)
	c, calls := apiStub(t, "7", http.StatusTooManyRequests, http.StatusTooManyRequests)

	resp, err := ask(c)
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if resp.TextContent() != "ok" {
		t.Errorf("response text = %q", resp.TextContent())
	}
	if calls.Load() != 3 {
		t.Errorf("API calls = %d, want 3 (two 429s, then success)", calls.Load())
	}
	want := []time.Duration{7 * time.Second, 7 * time.Second}
	if len(*waits) != 2 || (*waits)[0] != want[0] || (*waits)[1] != want[1] {
		t.Errorf("waits = %v, want %v: retry-after must be honoured", *waits, want)
	}
}

func TestCreateMessage_Retries529AndBacksOffWithoutRetryAfter(t *testing.T) {
	waits := fakeSleep(t)
	c, calls := apiStub(t, "", statusOverloaded, statusOverloaded)

	if _, err := ask(c); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if calls.Load() != 3 {
		t.Errorf("API calls = %d, want 3", calls.Load())
	}
	want := []time.Duration{baseBackoff, 2 * baseBackoff}
	if len(*waits) != 2 || (*waits)[0] != want[0] || (*waits)[1] != want[1] {
		t.Errorf("waits = %v, want doubling backoff %v", *waits, want)
	}
}

func TestCreateMessage_GivesUpAfterMaxRetries(t *testing.T) {
	waits := fakeSleep(t)
	always := make([]int, maxRetries+5)
	for i := range always {
		always[i] = http.StatusTooManyRequests
	}
	c, calls := apiStub(t, "1", always...)

	_, err := ask(c)
	if !IsRateLimit(err) {
		t.Fatalf("err = %v, want the 429 so callers can still tell", err)
	}
	if got := int(calls.Load()); got != maxRetries+1 {
		t.Errorf("API calls = %d, want %d", got, maxRetries+1)
	}
	if len(*waits) != maxRetries {
		t.Errorf("waits = %d, want %d", len(*waits), maxRetries)
	}
}

func TestCreateMessage_DoesNotRetryOtherErrorsOrLongWaits(t *testing.T) {
	waits := fakeSleep(t)

	c, calls := apiStub(t, "", http.StatusBadRequest)
	if _, err := ask(c); err == nil {
		t.Fatal("a 400 must be returned, not retried")
	}
	if calls.Load() != 1 {
		t.Errorf("API calls after a 400 = %d, want 1", calls.Load())
	}

	// A retry-after longer than the cap is not waited out.
	c, calls = apiStub(t, "3600", http.StatusTooManyRequests)
	if _, err := ask(c); !IsRateLimit(err) {
		t.Fatalf("err = %v, want the 429", err)
	}
	if calls.Load() != 1 || len(*waits) != 0 {
		t.Errorf("calls = %d, waits = %v: an hour-long retry-after must not be slept", calls.Load(), *waits)
	}
}

// A wait that is cut short by the context reports the context's error,
// not the 429 that started the wait.
func TestCreateMessage_StopsWaitingWhenContextEnds(t *testing.T) {
	c, calls := apiStub(t, "30", http.StatusTooManyRequests)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.CreateMessage(ctx, &Request{Model: "m", MaxTokens: 1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls.Load() > 1 {
		t.Errorf("API calls = %d, want at most 1", calls.Load())
	}
}

// With a person waiting, the waits together stay inside the budget the
// caller put on the context, and the 429 comes back once they would not.
func TestCreateMessage_RetryBudgetCapsTheTotalWait(t *testing.T) {
	waits := fakeSleep(t)
	c, calls := apiStub(t, "4", http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusTooManyRequests)
	ctx := WithRetryBudget(context.Background(), InteractiveRetryBudget)

	_, err := c.CreateMessage(ctx, &Request{Model: "m", MaxTokens: 1})
	if !IsRateLimit(err) {
		t.Fatalf("err = %v, want the rate limit once the budget is spent", err)
	}
	// 4s + 4s fit in 10s; a third 4s would not.
	if len(*waits) != 2 || calls.Load() != 3 {
		t.Errorf("waits = %v over %d calls, want two 4s waits and three calls", *waits, calls.Load())
	}

	// One wait longer than the whole budget is not started at all.
	waits = fakeSleep(t)
	c, calls = apiStub(t, "30", http.StatusTooManyRequests)
	if _, err := c.CreateMessage(ctx, &Request{Model: "m", MaxTokens: 1}); !IsRateLimit(err) {
		t.Fatalf("err = %v, want the rate limit", err)
	}
	if len(*waits) != 0 || calls.Load() != 1 {
		t.Errorf("waits = %v over %d calls, want no wait and one call", *waits, calls.Load())
	}

	// Without a budget the same 30s is worth waiting for.
	waits = fakeSleep(t)
	c, _ = apiStub(t, "30", http.StatusTooManyRequests)
	if _, err := ask(c); err != nil || len(*waits) != 1 {
		t.Errorf("unbudgeted call: err %v, waits %v; want one 30s wait and success", err, *waits)
	}
}

func TestRetryAfterHeader(t *testing.T) {
	now := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := map[string]time.Duration{
		"":     0,
		"12":   12 * time.Second,
		"0.5":  500 * time.Millisecond,
		"-3":   0,
		"soon": 0,
		now.Add(90 * time.Second).Format(http.TimeFormat): 90 * time.Second,
		now.Add(-time.Minute).Format(http.TimeFormat):     0,
	}
	for v, want := range cases {
		h := http.Header{}
		if v != "" {
			h.Set("Retry-After", v)
		}
		if got := ParseRetryAfter(h, now); got != want {
			t.Errorf("ParseRetryAfter(%q) = %v, want %v", v, got, want)
		}
	}
}

// Two requests on one tenant's key are in flight and both get a 429 with
// Retry-After 5, the second 100 ms after the first. The first sleeps its
// five seconds and wakes inside the rest the second one extended; it
// waits out the remainder and then makes a real request, which succeeds.
// (It used to sleep and then fail on that rest.)
func TestCreateMessage_ConcurrentTenant429sWaitOutTheExtendedRest(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(Response{Type: "message", StopReason: "end_turn",
			Content: []Content{{Type: "text", Text: "ok"}}})
	}))
	t.Cleanup(srv.Close)
	c := NewClientAt("global-key", srv.URL)
	ctx := WithKey(context.Background(), uuid.New(), "sk-ant-tenant-concurrent")

	clock := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	var waits []time.Duration
	origNow, origSleep := now, sleepFn
	t.Cleanup(func() { now, sleepFn = origNow, origSleep })
	now = func() time.Time { return clock }
	sleepFn = func(_ context.Context, d time.Duration) error {
		if len(waits) == 0 {
			// The other request's 429 lands 100 ms into this sleep.
			clock = clock.Add(100 * time.Millisecond)
			k, _ := c.pickKey(ctx)
			h := http.Header{}
			h.Set("Retry-After", "5")
			c.startCooldown(k, "m", h)
			d -= 100 * time.Millisecond
			waits = append(waits, 100*time.Millisecond+d)
		} else {
			waits = append(waits, d)
		}
		clock = clock.Add(d)
		return nil
	}

	if _, err := c.CreateMessage(ctx, &Request{Model: "m", MaxTokens: 1}); err != nil {
		t.Fatalf("err = %v after %d call(s) and waits %v; want success once the extended rest is over", err, calls.Load(), waits)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("calls = %d, want 2", n)
	}
	if len(waits) != 2 || waits[0] != 5*time.Second || waits[1] != 100*time.Millisecond {
		t.Errorf("waits = %v, want 5s and then the 100ms the other request added", waits)
	}
}
