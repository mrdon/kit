// Package sandbox is Kit's side of the sandbox runner
// (docs/agent-sandbox.md): registration, the /runner/stream WebSocket,
// routing sessions to a tenant's runners, and the runner-backed
// implementation of agents.Sandbox. The runner itself is in the runner
// subpackage and cmd/kit-runner; the wire contract is in proto.
package sandbox

import (
	"time"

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
}

// Service is the Kit side of the runner protocol for one process.
type Service struct {
	pool     *pgxpool.Pool
	presence Presence
	opts     Options
	hub      *hub
	dist     *distStore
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
	return &Service{
		pool: pool, presence: presence, opts: opts, hub: newHub(),
		dist: &distStore{dir: opts.DistDir, imageDir: opts.ImageDir},
	}
}

// Sandbox returns the runner-backed agents.Sandbox.
func (s *Service) Sandbox() agents.Sandbox { return &runnerSandbox{svc: s} }

// Close drops every runner connection. Runners reconnect on their own, to
// whichever Kit process is serving by then.
func (s *Service) Close() {
	for _, lr := range s.hub.all() {
		lr.closeConn()
	}
}
