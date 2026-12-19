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

	// ToolClearKey is the gated tool that removes a tenant's key. It is
	// named here because the delete guard checks that the approval on the
	// context belongs to a card for exactly this tool.
	ToolClearKey = "clear_anthropic_key"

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

// stored is what one read of a tenant's key row found.
type stored struct {
	key      string // empty: the tenant has no key
	rejected bool   // the row carries a "rejected" mark
}

var cache = struct {
	mu      sync.Mutex
	entries map[uuid.UUID]cached
	// gen counts invalidations per tenant, so a lookup that started
	// before an invalidation can't put its stale answer back.
	gen map[uuid.UUID]uint64
	// rejected holds, per tenant, the suffix of a key this process knows
	// to be marked rejected: it saw the rejection, or read the mark. It is
	// what lets the rejected and accepted hooks cost nothing in the
	// ordinary case.
	rejected map[uuid.UUID]string
	// errLogged is when a failed lookup was last logged, per tenant.
	errLogged map[uuid.UUID]time.Time
}{
	entries: map[uuid.UUID]cached{}, gen: map[uuid.UUID]uint64{},
	rejected: map[uuid.UUID]string{}, errLogged: map[uuid.UUID]time.Time{},
}

// lookupErrLogEvery spaces out the error logged while a tenant's key
// can't be read: every request for that tenant hits the failure.
const lookupErrLogEvery = time.Minute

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
		if shouldLogLookupError(tenantID) {
			slog.Error("llmkeys: looking up the tenant's Anthropic key; its AI calls will fail until this is fixed "+
				"(logged at most once a minute per tenant)", "tenant_id", tenantID, "error", err)
		}
		return anthropic.WithKeyError(ctx, tenantID, err)
	}
	if key == "" {
		return anthropic.WithGlobalKey(ctx)
	}
	return anthropic.WithKey(ctx, tenantID, key)
}

func shouldLogLookupError(tenantID uuid.UUID) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if last, ok := cache.errLogged[tenantID]; ok && now().Sub(last) < lookupErrLogEvery {
		return false
	}
	cache.errLogged[tenantID] = now()
	return true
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

	got, err := load(ctx, pool, enc, tenantID)
	if err != nil {
		return "", err
	}
	cache.mu.Lock()
	if cache.gen[tenantID] == gen {
		cache.entries[tenantID] = cached{key: got.key, expires: now().Add(cacheTTL)}
		// What the row says wins over what this process remembered: another
		// Kit process may have marked the key, or cleared the mark.
		if got.rejected {
			cache.rejected[tenantID] = anthropic.KeySuffix(got.key)
		} else {
			delete(cache.rejected, tenantID)
		}
	}
	cache.mu.Unlock()
	return got.key, nil
}

// load reads and decrypts the tenant's key. Every query is filtered by
// tenant_id, so one tenant's row can never answer for another.
func load(ctx context.Context, pool *pgxpool.Pool, enc *crypto.Encryptor, tenantID uuid.UUID) (stored, error) {
	if pool == nil {
		return stored{}, errors.New("no database pool")
	}
	integ, err := models.GetIntegration(ctx, pool, tenantID, Provider, AuthType, nil)
	if err != nil {
		return stored{}, err
	}
	if integ == nil {
		return stored{}, nil
	}
	primaryEnc, _, err := models.GetIntegrationTokens(ctx, pool, tenantID, integ.ID)
	if err != nil {
		return stored{}, err
	}
	if primaryEnc == "" {
		return stored{}, errors.New("the stored Anthropic key is empty")
	}
	if enc == nil {
		return stored{}, errors.New("no encryptor to open the stored Anthropic key")
	}
	key, err := enc.Decrypt(primaryEnc)
	if err != nil {
		return stored{}, errors.New("decrypting the stored Anthropic key failed")
	}
	if key == "" {
		return stored{}, errors.New("the stored Anthropic key is empty")
	}
	_, rejected := integ.Config[ConfigRejectedAt]
	return stored{key: key, rejected: rejected}, nil
}

// Invalidate drops what this process has cached for a tenant. Called
// whenever its key is saved or cleared.
func Invalidate(tenantID uuid.UUID) {
	cache.mu.Lock()
	delete(cache.entries, tenantID)
	delete(cache.rejected, tenantID)
	delete(cache.errLogged, tenantID)
	cache.gen[tenantID]++
	cache.mu.Unlock()
}
