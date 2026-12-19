package anthropic

// Per-key cooldown. A 429 says one key's rate limit is spent, so only that
// key rests: another tenant's key, and the global key, keep working.
//
// The request path consults this in two places: checkCooldown before a
// request goes out, startCooldown when a 429 comes back. Both are keyed
// by the key the request uses, so a retry loop wrapped around the request
// (see RetryAfter) composes with it: a cooling key answers immediately
// with a 429-shaped error carrying how long to wait, and never touches
// the network.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// defaultCooldown applies when a 429 carries no usable retry-after.
	defaultCooldown = 10 * time.Second
	// maxCooldown bounds a retry-after so one odd header can't park a key
	// for an hour.
	maxCooldown = 5 * time.Minute
)

// now is the clock, swapped in tests.
var now = time.Now

// cooldowns is process-wide: Kit builds more than one Client, and a key
// is rate limited by Anthropic whichever of them sends the request.
var cooldowns = struct {
	mu    sync.Mutex
	until map[string]time.Time
}{until: map[string]time.Time{}}

// cooldownID keys the table without holding the secret. The base URL is
// part of it so a test server's 429 can't rest a key used elsewhere.
func (c *Client) cooldownID(k pickedKey) string {
	sum := sha256.Sum256([]byte(c.baseURL + "\x00" + k.secret))
	return hex.EncodeToString(sum[:])
}

// checkCooldown refuses a request whose key is resting.
func (c *Client) checkCooldown(k pickedKey) error {
	id := c.cooldownID(k)
	cooldowns.mu.Lock()
	until, ok := cooldowns.until[id]
	if ok && !until.After(now()) {
		delete(cooldowns.until, id)
		ok = false
	}
	cooldowns.mu.Unlock()
	if !ok {
		return nil
	}
	return &CooldownError{Key: k.info, Until: until}
}

// startCooldown rests a key after a 429, for as long as the response asks.
func (c *Client) startCooldown(k pickedKey, h http.Header) {
	until := now().Add(retryAfterHeader(h))
	id := c.cooldownID(k)
	cooldowns.mu.Lock()
	if until.After(cooldowns.until[id]) {
		cooldowns.until[id] = until
	}
	cooldowns.mu.Unlock()
}

// retryAfterHeader reads retry-after as seconds or an HTTP date.
func retryAfterHeader(h http.Header) time.Duration {
	d := defaultCooldown
	if v := h.Get("Retry-After"); v != "" {
		if secs, err := strconv.ParseFloat(v, 64); err == nil && secs >= 0 {
			d = time.Duration(secs * float64(time.Second))
		} else if at, err := http.ParseTime(v); err == nil {
			d = at.Sub(now())
		}
	}
	return min(max(d, time.Second), maxCooldown)
}

// CooldownError is returned, without calling the API, while a key rests
// after a 429. It unwraps to a 429 APIError so IsRateLimit holds.
type CooldownError struct {
	Key   KeyInfo
	Until time.Time
}

func (e *CooldownError) Error() string {
	return fmt.Sprintf("the %s Anthropic key is rate limited; retry in %s",
		e.Key.Source, time.Until(e.Until).Round(time.Second))
}

func (e *CooldownError) Unwrap() error {
	return &APIError{StatusCode: http.StatusTooManyRequests, Body: "key cooling down after a rate limit"}
}

// RetryAfter reports how long to wait before retrying a call that failed
// because its key is resting. ok is false for any other error.
func RetryAfter(err error) (wait time.Duration, ok bool) {
	var ce *CooldownError
	if !errors.As(err, &ce) {
		return 0, false
	}
	return max(ce.Until.Sub(now()), 0), true
}
