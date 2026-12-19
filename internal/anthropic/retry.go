package anthropic

// Retrying the Messages API when it says "not now": 429 (rate limited) and
// 529 (overloaded). Several agent runs share one rate limit, so a 429 is
// often a few seconds of waiting away from succeeding, and the API says
// how many in its retry-after header.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// statusOverloaded is Anthropic's "overloaded_error".
	statusOverloaded = 529
	// maxRetries is how many times one CreateMessage call tries again.
	maxRetries = 3
	// maxRetryWait is the longest single wait. A retry-after beyond it is
	// not worth holding a run (or a person in Slack) for: the error goes
	// back to the caller instead.
	maxRetryWait = 60 * time.Second
	// baseBackoff is the first wait when the API gave no retry-after; it
	// doubles on each further attempt.
	baseBackoff = 2 * time.Second
)

// sleepFn waits for d or until ctx ends. A package variable so tests can
// run the retry loop without really waiting.
var sleepFn = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// InteractiveRetryBudget is the total a caller with a person waiting on
// it (a Slack message, a console or card chat) should spend waiting to
// retry. Past it, telling them now beats answering late.
const InteractiveRetryBudget = 10 * time.Second

type retryBudgetKey struct{}

// WithRetryBudget caps the total time CreateMessage calls made under ctx
// may spend waiting between retries. Without it a call may wait up to
// maxRetries times maxRetryWait, which suits a background job and not a
// person in a conversation.
func WithRetryBudget(ctx context.Context, total time.Duration) context.Context {
	return context.WithValue(ctx, retryBudgetKey{}, total)
}

// retryBudget returns the cap WithRetryBudget set, if any.
func retryBudget(ctx context.Context) (time.Duration, bool) {
	d, ok := ctx.Value(retryBudgetKey{}).(time.Duration)
	return d, ok
}

// CreateMessage sends a request to the Claude Messages API. A 429 or 529
// is retried up to maxRetries times, waiting as long as the response's
// retry-after header asks (or backing off when it has none), within the
// caller's retry budget if ctx carries one. The error from the last
// attempt is returned if it never succeeds, so callers' IsRateLimit
// handling still sees a 429 that would not clear. If ctx ends during a
// wait, its error is returned.
func (c *Client) CreateMessage(ctx context.Context, req *Request) (*Response, error) {
	budget, limited := retryBudget(ctx)
	var waited time.Duration
	for attempt := 0; ; attempt++ {
		resp, err := c.createMessageOnce(ctx, req)
		if err == nil {
			return resp, nil
		}
		wait, ok := retryDecision(err, attempt)
		if !ok || (limited && waited+wait > budget) {
			return nil, err
		}
		slog.Warn("anthropic asked us to slow down; retrying",
			"attempt", attempt+1, "wait", wait.String(), "error", err)
		if sleepErr := sleepFn(ctx, wait); sleepErr != nil {
			return nil, sleepErr
		}
		waited += wait
	}
}

// retryDecision says whether err is worth another attempt and how long to
// wait first. attempt counts the tries already made, from zero. It is the
// one place that decides: an error type that must never be retried, or
// that carries its own wait, is handled by adding a case here.
func retryDecision(err error, attempt int) (time.Duration, bool) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || attempt >= maxRetries {
		return 0, false
	}
	if apiErr.StatusCode != http.StatusTooManyRequests && apiErr.StatusCode != statusOverloaded {
		return 0, false
	}
	wait := apiErr.RetryAfter
	if wait <= 0 {
		wait = baseBackoff << attempt
	}
	if wait > maxRetryWait {
		return 0, false
	}
	return wait, true
}

// ParseRetryAfter reads the retry-after header: a number of seconds, or
// an HTTP date. Zero when it is missing or unreadable. It is the only
// parser of that header in this package.
func ParseRetryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs * float64(time.Second))
	}
	if at, err := http.ParseTime(v); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}
