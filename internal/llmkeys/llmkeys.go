// Package llmkeys decides which Anthropic key a tenant's AI calls use.
//
// A tenant may store its own key (an integrations row, provider
// "anthropic", encrypted). Stamp looks it up and marks the context, and
// the Anthropic client reads the mark on every request. Stamp is called
// wherever a tenant's work begins: the HTTP middleware, the scheduler,
// the Slack event handler, the agent loop, and each goroutine that starts
// from a bare context. A call whose context was never stamped still goes
// out, on the global key, and the client logs it as a bug.
package llmkeys

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
)

const (
	// Provider and AuthType identify the integrations row holding a
	// tenant's key.
	Provider = "anthropic"
	AuthType = "api_key"

	// Non-secret config entries on that row.
	ConfigKeySuffix      = "key_suffix"
	ConfigRejectedAt     = "rejected_at"
	ConfigRejectedStatus = "rejected_status"

	// cacheTTL bounds how long a process trusts what it read. A save or a
	// clear in this process invalidates at once; another Kit process picks
	// the change up within this long.
	cacheTTL = 60 * time.Second
)

// now is the clock, swapped in tests.
var now = time.Now

type cached struct {
	key     string // empty: the tenant has no key
	expires time.Time
}

var cache = struct {
	mu      sync.Mutex
	entries map[uuid.UUID]cached
	// gen counts invalidations per tenant, so a lookup that started
	// before an invalidation can't put its stale answer back.
	gen map[uuid.UUID]uint64
}{entries: map[uuid.UUID]cached{}, gen: map[uuid.UUID]uint64{}}

// Stamp returns ctx marked with the key tenantID's AI calls must use: its
// own if it has one, otherwise the global key. If the key can't be looked
// up or decrypted the context is marked so calls fail; quietly using the
// global key would bill Kit for a tenant that set its own.
//
// It is cheap to call repeatedly: the answer is cached for about a minute.
// A zero tenantID returns ctx unchanged.
func Stamp(ctx context.Context, pool *pgxpool.Pool, enc *crypto.Encryptor, tenantID uuid.UUID) context.Context {
	if tenantID == uuid.Nil {
		return ctx
	}
	key, err := lookup(ctx, pool, enc, tenantID)
	if err != nil {
		slog.Error("llmkeys: looking up the tenant's Anthropic key; its AI calls will fail until this is fixed",
			"tenant_id", tenantID, "error", err)
		return anthropic.WithKeyError(ctx, tenantID, err)
	}
	if key == "" {
		return anthropic.WithGlobalKey(ctx)
	}
	return anthropic.WithKey(ctx, tenantID, key)
}

// lookup returns the tenant's key ("" if it has none), from the cache or
// the database.
func lookup(ctx context.Context, pool *pgxpool.Pool, enc *crypto.Encryptor, tenantID uuid.UUID) (string, error) {
	cache.mu.Lock()
	if e, ok := cache.entries[tenantID]; ok && e.expires.After(now()) {
		cache.mu.Unlock()
		return e.key, nil
	}
	gen := cache.gen[tenantID]
	cache.mu.Unlock()

	key, err := load(ctx, pool, enc, tenantID)
	if err != nil {
		return "", err
	}
	cache.mu.Lock()
	if cache.gen[tenantID] == gen {
		cache.entries[tenantID] = cached{key: key, expires: now().Add(cacheTTL)}
	}
	cache.mu.Unlock()
	return key, nil
}

// load reads and decrypts the tenant's key. Every query is filtered by
// tenant_id, so one tenant's row can never answer for another.
func load(ctx context.Context, pool *pgxpool.Pool, enc *crypto.Encryptor, tenantID uuid.UUID) (string, error) {
	if pool == nil {
		return "", errors.New("no database pool")
	}
	integ, err := models.GetIntegration(ctx, pool, tenantID, Provider, AuthType, nil)
	if err != nil {
		return "", err
	}
	if integ == nil {
		return "", nil
	}
	primaryEnc, _, err := models.GetIntegrationTokens(ctx, pool, tenantID, integ.ID)
	if err != nil {
		return "", err
	}
	if primaryEnc == "" {
		return "", errors.New("the stored Anthropic key is empty")
	}
	if enc == nil {
		return "", errors.New("no encryptor to open the stored Anthropic key")
	}
	key, err := enc.Decrypt(primaryEnc)
	if err != nil {
		return "", errors.New("decrypting the stored Anthropic key failed")
	}
	if key == "" {
		return "", errors.New("the stored Anthropic key is empty")
	}
	return key, nil
}

// Invalidate drops what this process has cached for a tenant. Called
// whenever its key is saved or cleared.
func Invalidate(tenantID uuid.UUID) {
	cache.mu.Lock()
	delete(cache.entries, tenantID)
	cache.gen[tenantID]++
	cache.mu.Unlock()
}

// --- process defaults ---

// AdminNotifier tells a tenant's admins something they must act on.
type AdminNotifier func(ctx context.Context, tenantID uuid.UUID, title, body string)

var defaults struct {
	mu     sync.RWMutex
	pool   *pgxpool.Pool
	enc    *crypto.Encryptor
	notify AdminNotifier
}

// Configure gives the package the pool and encryptor StampTenant uses,
// and starts reacting to keys Anthropic rejects. Call once at startup,
// before anything serves a request.
func Configure(pool *pgxpool.Pool, enc *crypto.Encryptor) {
	defaults.mu.Lock()
	defaults.pool, defaults.enc = pool, enc
	defaults.mu.Unlock()
	anthropic.SetKeyRejectedHook(onKeyRejected)
}

// SetAdminNotifier sets how admins are told their key was rejected.
func SetAdminNotifier(fn AdminNotifier) {
	defaults.mu.Lock()
	defaults.notify = fn
	defaults.mu.Unlock()
}

func configured() (*pgxpool.Pool, *crypto.Encryptor, AdminNotifier) {
	defaults.mu.RLock()
	defer defaults.mu.RUnlock()
	return defaults.pool, defaults.enc, defaults.notify
}

// StampTenant is Stamp with the pool and encryptor from Configure, for
// callers that hold neither (HTTP middleware, the agent loop). Before
// Configure it returns ctx unchanged, which the client then reports as an
// unstamped call.
func StampTenant(ctx context.Context, tenantID uuid.UUID) context.Context {
	pool, enc, _ := configured()
	if pool == nil {
		return ctx
	}
	return Stamp(ctx, pool, enc, tenantID)
}

// onKeyRejected runs when Anthropic answers a tenant's key with 401 or
// 403. The failed call has already returned its error; this records the
// rejection on the key and tells the admins, once per stored key however
// many calls fail and however many Kit processes see it.
func onKeyRejected(ctx context.Context, r anthropic.KeyRejection) {
	pool, _, notify := configured()
	if pool == nil || r.Key.TenantID == uuid.Nil {
		return
	}
	Invalidate(r.Key.TenantID)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// A key replaced moments ago can still be in another process's cache;
	// its rejection says nothing about the key stored now.
	if st, err := GetStatus(ctx, pool, r.Key.TenantID); err == nil && st.Suffix != r.Key.Suffix {
		return
	}
	first, err := models.MarkTenantIntegrationConfigOnce(ctx, pool, r.Key.TenantID, Provider, AuthType,
		ConfigRejectedAt, map[string]any{
			ConfigRejectedAt:     now().UTC().Format(time.RFC3339),
			ConfigRejectedStatus: r.Status,
		})
	if err != nil {
		slog.Error("llmkeys: recording a rejected Anthropic key", "tenant_id", r.Key.TenantID, "error", err)
		return
	}
	slog.Warn("anthropic rejected a tenant's API key; its AI calls fail until an admin replaces or clears it",
		"tenant_id", r.Key.TenantID, "key_suffix", r.Key.Suffix, "status", r.Status, "first_seen", first)
	if !first || notify == nil {
		return
	}
	notify(ctx, r.Key.TenantID, "Your Anthropic API key was rejected",
		fmt.Sprintf("Anthropic refused this workspace's API key (ending %s) with status %d, so Kit's AI features "+
			"are failing here. Kit will not fall back to its own key. Ask Kit to \"set the Anthropic key\" to enter a "+
			"working one, or to \"clear the Anthropic key\" to go back to Kit's.", r.Key.Suffix, r.Status))
}
