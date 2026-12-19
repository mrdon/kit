package llmkeys

// What happens when Anthropic rejects a tenant's key, and when it starts
// accepting it again.
//
// Both hooks run on the goroutine of the model call that triggered them,
// so neither waits on anything: they consult an in-memory map and, when
// there is something to do, hand it to a background goroutine with a
// short deadline. A slow database can delay the admins' notice; it can
// never hold up the call.

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
)

// bookkeepingTimeout bounds the background work a hook starts.
const bookkeepingTimeout = 10 * time.Second

// RejectedNotice is what the admins' notifier is told.
type RejectedNotice struct {
	TenantID  uuid.UUID
	KeySuffix string
}

// AdminNotifier tells a tenant's admins their key was rejected. It runs
// on a background goroutine with a short deadline on ctx.
type AdminNotifier func(ctx context.Context, n RejectedNotice)

var defaults struct {
	mu     sync.RWMutex
	pool   *pgxpool.Pool
	enc    *crypto.Encryptor
	notify AdminNotifier
}

// background counts the goroutines the hooks have started.
var background sync.WaitGroup

// Wait blocks until the background work started by rejected and accepted
// keys has finished. For shutdown, and for tests that check its effects.
func Wait() { background.Wait() }

// Configure gives the package the pool and encryptor StampTenant uses,
// and starts reacting to keys Anthropic rejects. Call once at startup,
// before anything serves a request.
func Configure(pool *pgxpool.Pool, enc *crypto.Encryptor) {
	defaults.mu.Lock()
	defaults.pool, defaults.enc = pool, enc
	defaults.mu.Unlock()
	anthropic.SetKeyRejectedHook(onKeyRejected)
	anthropic.SetKeyAcceptedHook(onKeyAccepted)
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

// onKeyRejected runs when Anthropic answers a tenant's key with a 401
// authentication_error. The failed call returns its own error; this
// records the rejection on the key and tells the admins, once per
// rejection however many calls fail and however many Kit processes see it.
func onKeyRejected(ctx context.Context, r anthropic.KeyRejection) {
	pool, _, notify := configured()
	if pool == nil || r.Key.TenantID == uuid.Nil {
		return
	}
	cache.mu.Lock()
	known := cache.rejected[r.Key.TenantID] == r.Key.Suffix
	cache.rejected[r.Key.TenantID] = r.Key.Suffix
	cache.mu.Unlock()
	if known {
		return // this process has already dealt with it
	}
	background.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, bookkeepingTimeout)
		defer cancel()
		recordRejection(ctx, pool, notify, r)
	})
}

func recordRejection(ctx context.Context, pool *pgxpool.Pool, notify AdminNotifier, r anthropic.KeyRejection) {
	// A key replaced moments ago can still be in another process's cache;
	// its rejection says nothing about the key stored now.
	if st, err := GetStatus(ctx, pool, r.Key.TenantID); err == nil && st.Suffix != r.Key.Suffix {
		forgetRejection(r.Key)
		return
	}
	first, err := models.MarkTenantIntegrationConfigOnce(ctx, pool, r.Key.TenantID, Provider, AuthType,
		ConfigRejectedAt, map[string]any{
			ConfigRejectedAt:     now().UTC().Format(time.RFC3339),
			ConfigRejectedStatus: r.Status,
		})
	if err != nil {
		// Forget it, so the next failing call tries to record it again.
		forgetRejection(r.Key)
		slog.Error("llmkeys: recording a rejected Anthropic key", "tenant_id", r.Key.TenantID, "error", err)
		return
	}
	slog.Warn("anthropic rejected a tenant's API key; its AI calls fail until an admin replaces or clears it",
		"tenant_id", r.Key.TenantID, "key_suffix", r.Key.Suffix, "status", r.Status, "first_seen", first)
	if first && notify != nil {
		notify(ctx, RejectedNotice{TenantID: r.Key.TenantID, KeySuffix: r.Key.Suffix})
	}
}

func forgetRejection(k anthropic.KeyInfo) {
	cache.mu.Lock()
	if cache.rejected[k.TenantID] == k.Suffix {
		delete(cache.rejected, k.TenantID)
	}
	cache.mu.Unlock()
}

// onKeyAccepted runs after every successful call on a tenant's key. If
// that key is marked rejected (Anthropic had a bad moment, or the key was
// re-enabled), the mark comes off, so the status is true again and a
// later rejection tells the admins again. For a key that isn't marked,
// which is every call but a handful, this is one map read.
func onKeyAccepted(ctx context.Context, k anthropic.KeyInfo) {
	cache.mu.Lock()
	marked := cache.rejected[k.TenantID] == k.Suffix && k.Suffix != ""
	if marked {
		delete(cache.rejected, k.TenantID)
	}
	cache.mu.Unlock()
	pool, _, _ := configured()
	if !marked || pool == nil {
		return
	}
	background.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, bookkeepingTimeout)
		defer cancel()
		cleared, err := models.RemoveTenantIntegrationConfigKeys(ctx, pool, k.TenantID, Provider, AuthType,
			ConfigKeySuffix, k.Suffix, []string{ConfigRejectedAt, ConfigRejectedStatus})
		if err != nil {
			slog.Error("llmkeys: clearing the rejected mark on a working Anthropic key", "tenant_id", k.TenantID, "error", err)
			return
		}
		if cleared {
			slog.Info("a tenant's Anthropic key is working again; cleared its rejected mark",
				"tenant_id", k.TenantID, "key_suffix", k.Suffix)
		}
	})
}
