// Package sandbox is Kit's side of the sandbox runner
// (docs/agent-sandbox.md): registration, the /runner/stream WebSocket,
// routing sessions to a tenant's runners, and the runner-backed
// implementation of agents.Sandbox. The runner itself is in the runner
// subpackage and cmd/kit-runner; the wire contract is in proto.
package sandbox

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox/proto"
)

// Options configure a Service. Zero values are production defaults.
type Options struct {
	// BaseURL is Kit's public origin, for install commands.
	BaseURL string
	// MinVersion, if set, is the oldest runner release allowed to
	// connect (vMAJOR.MINOR.PATCH). Unparseable versions (dev builds)
	// are let through.
	MinVersion string
	// DistDir holds the runner binaries Kit serves (see dist.go).
	DistDir string
	// ImageDir holds sandbox root images as <version>.tar.gz, and
	// DefaultImage names the version sessions use when they ask for none.
	ImageDir     string
	DefaultImage string
	// DevTokens enables the loopback-only dev registration endpoint.
	DevTokens bool

	// PingInterval and HelloTimeout are shortened by tests.
	PingInterval time.Duration
	HelloTimeout time.Duration

	// Grace is how long a session is held for a runner whose connection
	// dropped before it is lost (proto.GraceSeconds when zero).
	Grace time.Duration
	// OwnerGrace is how long a session the runner still has, but that no
	// Kit process is driving, is kept for a run to come back to before
	// it is destroyed. It has to cover the scheduler finding the run
	// abandoned, which right after a deploy takes fifteen minutes.
	OwnerGrace time.Duration
	// LeaseTTL is how long an owner lease lasts without renewal.
	LeaseTTL time.Duration
	// ReattachWait is how long a resuming run waits for the runner that
	// holds its session to connect to this process.
	ReattachWait time.Duration
	// OwnerID names this process in owner leases; random when empty.
	OwnerID string
}

// Defaults for the R3 timings.
const (
	defaultOwnerGrace   = 20 * time.Minute
	defaultLeaseTTL     = 90 * time.Second
	defaultReattachWait = 45 * time.Second
)

// Service is the Kit side of the runner protocol for one process.
type Service struct {
	pool     *pgxpool.Pool
	presence Presence
	opts     Options
	hub      *hub
	dist     *distStore
	// owner is this process's name in session owner leases.
	owner string
	// draining is set when the process is shutting down: no new sessions.
	draining atomic.Bool
	// released ends the wait of calls on a halted service (Halt).
	released    chan struct{}
	releaseOnce sync.Once
}

// New builds a Service. presence may be nil, in which case runners cannot
// connect at all: "no REDIS_URL, no runners".
func New(pool *pgxpool.Pool, presence Presence, opts Options) *Service {
	if opts.PingInterval <= 0 {
		opts.PingInterval = proto.PingIntervalSeconds * time.Second
	}
	if opts.HelloTimeout <= 0 {
		opts.HelloTimeout = 20 * time.Second
	}
	if opts.Grace <= 0 {
		opts.Grace = proto.GraceSeconds * time.Second
	}
	if opts.OwnerGrace <= 0 {
		opts.OwnerGrace = defaultOwnerGrace
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = defaultLeaseTTL
	}
	if opts.ReattachWait <= 0 {
		opts.ReattachWait = defaultReattachWait
	}
	if opts.OwnerID == "" {
		opts.OwnerID = uuid.NewString()
	}
	return &Service{
		pool: pool, presence: presence, opts: opts, hub: newHub(), owner: opts.OwnerID,
		released: make(chan struct{}),
		dist:     &distStore{dir: opts.DistDir, imageDir: opts.ImageDir},
	}
}

// Drain stops the service taking new sandbox sessions: the process is
// shutting down, and a session opened now would be orphaned at once.
// Sessions already open keep working until their runs let go of them.
func (s *Service) Drain() { s.draining.Store(true) }

// Sandbox returns the runner-backed agents.Sandbox.
func (s *Service) Sandbox() agents.Sandbox { return &runnerSandbox{svc: s} }

// Close drops every runner connection and lets go of every session this
// process still drives: their owner leases are released, so the next Kit
// process can take them over at once, and nothing here uses them again.
// The sandboxes themselves stay on their runners, which reconnect on
// their own to whichever Kit process is serving by then.
func (s *Service) Close() {
	s.Drain()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, sess := range s.hub.allSessions() {
		if sess.closed.Load() || sess.lost.Load() {
			continue
		}
		sess.disownQuietly()
		if _, err := releaseLease(ctx, s.pool, sess.tenantID, sess.id, s.owner); err != nil {
			slog.Warn("releasing sandbox session lease", "session", sess.id, "error", err)
		}
	}
	s.Halt()
}

// Halt stops this service the way a killed process stops: connections
// drop, sessions are no longer driven or renewed, and nothing is released
// or recorded, then or later. Leases run out on their own. A call on one
// of its sessions waits, as a call in a dead process never returns, until
// its context ends or ReleaseHalted is called. Tests use it to stand in
// for a crash; production never calls it.
func (s *Service) Halt() {
	s.Drain()
	for _, sess := range s.hub.allSessions() {
		sess.freeze()
	}
	s.hub.clearParked()
	for _, lr := range s.hub.all() {
		lr.closeConn()
	}
}

// ReleaseHalted lets calls blocked on a halted service's sessions return
// (as lost), so a test can end the goroutines it left there.
func (s *Service) ReleaseHalted() {
	s.releaseOnce.Do(func() { close(s.released) })
}
