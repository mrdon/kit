package sandbox

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// presenceTTL is how long a runner counts as online after its last
// heartbeat: the protocol's 45 s of silence.
const presenceTTL = proto.SilenceTimeoutSeconds * time.Second

// Presence records which runners are online. It is short-lived state: a
// key per runner that expires 45 s after the last heartbeat, so a runner
// whose Kit process died simply ages out. Losing it loses nothing durable;
// the next heartbeat puts it back.
type Presence interface {
	// Beat marks a runner online for another presenceTTL.
	Beat(ctx context.Context, tenantID, runnerID uuid.UUID) error
	// Drop marks it offline now.
	Drop(ctx context.Context, tenantID, runnerID uuid.UUID) error
	// Online reports which of ids are online.
	Online(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]bool, error)
}

// redisPresence is the production Presence. Keys carry the tenant so one
// tenant's listing can never be answered from another's runners.
type redisPresence struct{ rdb *redis.Client }

// NewRedisPresence returns a Presence backed by Redis.
func NewRedisPresence(rdb *redis.Client) Presence { return &redisPresence{rdb: rdb} }

func presenceKey(tenantID, runnerID uuid.UUID) string {
	return "kit:runner:presence:" + tenantID.String() + ":" + runnerID.String()
}

func (p *redisPresence) Beat(ctx context.Context, tenantID, runnerID uuid.UUID) error {
	if err := p.rdb.Set(ctx, presenceKey(tenantID, runnerID), "1", presenceTTL).Err(); err != nil {
		return fmt.Errorf("recording runner presence: %w", err)
	}
	return nil
}

func (p *redisPresence) Drop(ctx context.Context, tenantID, runnerID uuid.UUID) error {
	if err := p.rdb.Del(ctx, presenceKey(tenantID, runnerID)).Err(); err != nil {
		return fmt.Errorf("clearing runner presence: %w", err)
	}
	return nil
}

func (p *redisPresence) Online(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := make(map[uuid.UUID]bool, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = presenceKey(tenantID, id)
	}
	vals, err := p.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("reading runner presence: %w", err)
	}
	for i, v := range vals {
		out[ids[i]] = v != nil
	}
	return out, nil
}

// memoryPresence keeps presence in this process. It is for development
// (make dev without Redis) only: production has no runners without Redis,
// because two Kit processes must agree on who is online.
type memoryPresence struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// NewMemoryPresence returns an in-process Presence for development.
func NewMemoryPresence() Presence { return &memoryPresence{seen: map[string]time.Time{}} }

func (p *memoryPresence) Beat(_ context.Context, tenantID, runnerID uuid.UUID) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen[presenceKey(tenantID, runnerID)] = time.Now()
	return nil
}

func (p *memoryPresence) Drop(_ context.Context, tenantID, runnerID uuid.UUID) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.seen, presenceKey(tenantID, runnerID))
	return nil
}

func (p *memoryPresence) Online(_ context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		at, ok := p.seen[presenceKey(tenantID, id)]
		out[id] = ok && time.Since(at) < presenceTTL
	}
	return out, nil
}
