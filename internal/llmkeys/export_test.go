package llmkeys

import (
	"time"

	"github.com/google/uuid"
)

// SetNowForTest swaps the cache clock and returns a restore func.
func SetNowForTest(fn func() time.Time) (restore func()) {
	old := now
	now = fn
	return func() { now = old }
}

// ResetForTest empties the cache and the process defaults.
func ResetForTest() {
	cache.mu.Lock()
	cache.entries = map[uuid.UUID]cached{}
	cache.rejected = map[uuid.UUID]string{}
	cache.errLogged = map[uuid.UUID]time.Time{}
	cache.mu.Unlock()
	defaults.mu.Lock()
	defaults.pool, defaults.enc, defaults.notify = nil, nil, nil
	defaults.mu.Unlock()
}
