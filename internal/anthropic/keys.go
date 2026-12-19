package anthropic

// Which API key a call uses. A tenant may bring its own Anthropic key;
// every call made for that tenant must then use it, and a tenant without
// one stays on Kit's global key. The choice rides on the context:
// internal/llmkeys stamps it where a tenant's work begins, and the client
// reads it on every request.
//
// Three stamps exist: a tenant key, "this tenant has no key, use the
// global one", and "looking the key up failed" (the call fails rather than
// quietly billing the global key). A context with no stamp at all is a
// bug: the call still goes out on the global key, and is logged once per
// call site so it can be found and fixed.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
)

// KeySource says whose key a call used.
type KeySource string

const (
	KeySourceTenant KeySource = "tenant"
	KeySourceGlobal KeySource = "global"
)

// KeyInfo identifies a key without holding it: safe to log and to store.
type KeyInfo struct {
	Source KeySource
	// Suffix is the key's last four characters.
	Suffix string
	// TenantID is the tenant a tenant key belongs to; uuid.Nil for the
	// global key.
	TenantID uuid.UUID
}

// KeySuffix returns the last four characters of a key, the only part of
// one that is ever stored or shown.
func KeySuffix(key string) string {
	if len(key) <= 4 {
		return ""
	}
	return key[len(key)-4:]
}

// keyStamp is the context value. It is stored by pointer and prints as a
// fixed string, so a stray %v or %#v of a context can never leak a key
// (fmt prints a nested pointer as an address, never what it points at).
type keyStamp struct {
	tenantID uuid.UUID
	secret   string // empty: use the global key
	err      error  // set: the lookup failed, so calls must fail
}

func (*keyStamp) String() string   { return "anthropic.keyStamp(redacted)" }
func (*keyStamp) GoString() string { return "anthropic.keyStamp(redacted)" }

type keyCtxKey struct{}

// WithKey stamps ctx so calls made with it use the tenant's own key.
func WithKey(ctx context.Context, tenantID uuid.UUID, apiKey string) context.Context {
	return context.WithValue(ctx, keyCtxKey{}, &keyStamp{tenantID: tenantID, secret: apiKey})
}

// WithGlobalKey stamps ctx as deliberately using Kit's global key: the
// tenant has none of its own, or the work belongs to no tenant.
func WithGlobalKey(ctx context.Context) context.Context {
	return context.WithValue(ctx, keyCtxKey{}, &keyStamp{})
}

// WithKeyError stamps ctx so calls made with it fail with err. Used when a
// tenant's key could not be looked up: falling back to the global key
// would bill the wrong account without anyone noticing.
func WithKeyError(ctx context.Context, tenantID uuid.UUID, err error) context.Context {
	return context.WithValue(ctx, keyCtxKey{}, &keyStamp{tenantID: tenantID, err: err})
}

// StampedKey reports the stamp on ctx. ok is false when ctx was never
// stamped. For a global stamp the Suffix is empty; ask Client.KeyInfo for
// what a call would actually use.
func StampedKey(ctx context.Context) (info KeyInfo, ok bool) {
	st, ok := ctx.Value(keyCtxKey{}).(*keyStamp)
	if !ok {
		return KeyInfo{}, false
	}
	if st.secret == "" {
		return KeyInfo{Source: KeySourceGlobal}, true
	}
	return KeyInfo{Source: KeySourceTenant, Suffix: KeySuffix(st.secret), TenantID: st.tenantID}, true
}

// pickedKey is the key one request goes out on.
type pickedKey struct {
	secret string
	info   KeyInfo
}

// KeyInfo reports which key a call made with ctx would use, without
// logging anything. Callers record it for cost allocation.
func (c *Client) KeyInfo(ctx context.Context) KeyInfo {
	if st, ok := ctx.Value(keyCtxKey{}).(*keyStamp); ok && st.secret != "" {
		return KeyInfo{Source: KeySourceTenant, Suffix: KeySuffix(st.secret), TenantID: st.tenantID}
	}
	return c.globalInfo()
}

func (c *Client) globalInfo() KeyInfo {
	return KeyInfo{Source: KeySourceGlobal, Suffix: KeySuffix(c.apiKey)}
}

// pickKey chooses the key for a request made with ctx.
func (c *Client) pickKey(ctx context.Context) (pickedKey, error) {
	st, ok := ctx.Value(keyCtxKey{}).(*keyStamp)
	switch {
	case !ok:
		warnUnstamped()
		return pickedKey{secret: c.apiKey, info: c.globalInfo()}, nil
	case st.err != nil:
		return pickedKey{}, fmt.Errorf("choosing the Anthropic key for this workspace: %w", st.err)
	case st.secret == "":
		return pickedKey{secret: c.apiKey, info: c.globalInfo()}, nil
	}
	return pickedKey{
		secret: st.secret,
		info:   KeyInfo{Source: KeySourceTenant, Suffix: KeySuffix(st.secret), TenantID: st.tenantID},
	}, nil
}

// keyFailure turns a non-200 response into the error the caller sees,
// after noting what it says about the key: a 429 starts that key's
// cooldown, and a 401 or 403 on a tenant's key means the key is revoked
// or invalid.
func (c *Client) keyFailure(ctx context.Context, k pickedKey, resp *http.Response, apiErr *APIError) error {
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		c.startCooldown(k, resp.Header)
	case http.StatusUnauthorized, http.StatusForbidden:
		if k.info.Source == KeySourceTenant {
			if hook := keyRejectedHook.Load(); hook != nil {
				(*hook)(context.WithoutCancel(ctx), KeyRejection{Key: k.info, Status: resp.StatusCode})
			}
			return &KeyRejectedError{Key: k.info, API: apiErr}
		}
	}
	return apiErr
}

// KeyRejectedError is a 401 or 403 from Anthropic on a tenant's own key.
// The call is never retried on the global key: that would hide a broken
// key and bill Kit for the tenant's work.
type KeyRejectedError struct {
	Key KeyInfo
	API *APIError
}

func (e *KeyRejectedError) Error() string {
	return fmt.Sprintf("Anthropic rejected this workspace's API key (ending %s) with status %d; an admin needs to replace or clear it",
		e.Key.Suffix, e.API.StatusCode)
}

func (e *KeyRejectedError) Unwrap() error { return e.API }

// KeyRejection is what the rejected-key hook is told.
type KeyRejection struct {
	Key    KeyInfo
	Status int
}

var keyRejectedHook atomic.Pointer[func(context.Context, KeyRejection)]

// SetKeyRejectedHook registers the function called, synchronously, each
// time Anthropic rejects a tenant's key. The ctx it gets is detached from
// the request's cancellation. internal/llmkeys uses it to tell the
// tenant's admins; pass nil to remove it.
func SetKeyRejectedHook(fn func(context.Context, KeyRejection)) {
	if fn == nil {
		keyRejectedHook.Store(nil)
		return
	}
	keyRejectedHook.Store(&fn)
}

// CheckKey asks Anthropic whether key works, with one cheap GET /v1/models
// against this client's base URL. A 401 or 403 comes back as an *APIError.
func (c *Client) CheckKey(ctx context.Context, key string) error {
	_, err := c.listModelsWith(ctx, key, "limit=1")
	return err
}

// --- unstamped calls ---

var unstampedSites sync.Map // call site -> struct{}

const packagePrefix = "github.com/mrdon/kit/internal/anthropic."

// warnUnstamped logs the first unstamped call from each call site. Once
// per site keeps a hot path from flooding the log while still naming
// every place that needs fixing.
func warnUnstamped() {
	site := callSite()
	if _, seen := unstampedSites.LoadOrStore(site, struct{}{}); seen {
		return
	}
	slog.Warn("anthropic call with no tenant key stamp; using the global key. Stamp the context with llmkeys.Stamp where this work starts",
		"call_site", site)
}

// callSite names the first caller outside this package.
func callSite() string {
	pcs := make([]uintptr, 24)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if f.Function != "" && !strings.HasPrefix(f.Function, packagePrefix) {
			return fmt.Sprintf("%s (%s:%d)", f.Function, shortFile(f.File), f.Line)
		}
		if !more {
			return "unknown"
		}
	}
}

func shortFile(path string) string {
	if i := strings.Index(path, "/internal/"); i >= 0 {
		return path[i+1:]
	}
	if i := strings.Index(path, "/cmd/"); i >= 0 {
		return path[i+1:]
	}
	return path
}

// UnstampedCallSites lists every call site that has made an unstamped
// call in this process, sorted. Tests assert it stays empty across an
// entry point; it is also handy in a debugger.
func UnstampedCallSites() []string {
	var out []string
	unstampedSites.Range(func(k, _ any) bool {
		out = append(out, k.(string))
		return true
	})
	sort.Strings(out)
	return out
}

// ResetUnstampedCallSites forgets the sites seen so far. Test-only.
func ResetUnstampedCallSites() {
	unstampedSites.Range(func(k, _ any) bool {
		unstampedSites.Delete(k)
		return true
	})
}
