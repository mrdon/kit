package anthropic

// Per-key cooldown, for tenants' own keys only.
//
// A 429 on a tenant's key says that key's rate limit for that model is
// spent (Anthropic limits per model), so that key rests for that model:
// its other models, other tenants' keys and the global key keep working.
// While it rests, calls on it fail here without touching the network, so
// one tenant's burst can't keep hammering Anthropic.
//
// The global key deliberately gets no local cooldown. It is shared by
// every tenant without a key of its own, so parking it after one 429
// would stop all of them, on every model, for as long as one response
// asked. A 429 on the global key is returned as a plain *APIError for
// the caller (or a retry loop around the request) to deal with.
//
// The request path consults this in two places: checkCooldown before a
// request goes out, startCooldown when a 429 comes back. A cooling key
// answers with *CooldownError, which is not an *APIError and for which
// IsRateLimit is false (ask IsCoolingDown): a retry loop that retries 429s
// leaves it alone, which is right, because the wait is known and usually
// longer than a retry loop should sit.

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
func (c *Client) cooldownID(k pickedKey, model string) string {
	sum := sha256.Sum256([]byte(c.baseURL + "\x00" + k.secret + "\x00" + model))
	return hex.EncodeToString(sum[:])
}

// checkCooldown refuses a request on a tenant's key that is resting for
// this model. The global key never rests.
func (c *Client) checkCooldown(k pickedKey, model string) error {
	if k.info.Source != KeySourceTenant {
		return nil
	}
	id := c.cooldownID(k, model)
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
	return &CooldownError{Key: k.info, Model: model, Until: until}
}

// startCooldown rests a tenant's key for a model after a 429, for as long
// as the response asks.
func (c *Client) startCooldown(k pickedKey, model string, h http.Header) {
	if k.info.Source != KeySourceTenant {
		return
	}
	until := now().Add(retryAfterHeader(h))
	id := c.cooldownID(k, model)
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

// CooldownError is returned, without calling the API, while a tenant's
// key rests for a model after a 429. It is deliberately not an *APIError
// and not an IsRateLimit error (see the note at the top).
type CooldownError struct {
	Key   KeyInfo
	Model string
	Until time.Time
}

func (e *CooldownError) Error() string {
	return fmt.Sprintf("this workspace's Anthropic key (ending %s) is rate limited for %s; retry in %s",
		e.Key.Suffix, e.Model, time.Until(e.Until).Round(time.Second))
}

// IsCoolingDown reports whether err is a call refused locally because its
// key is resting after a 429.
func IsCoolingDown(err error) bool {
	var ce *CooldownError
	return errors.As(err, &ce)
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
