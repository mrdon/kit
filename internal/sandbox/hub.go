package sandbox

import (
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// liveRunner is one runner connected to this Kit process.
type liveRunner struct {
	id       uuid.UUID
	tenantID uuid.UUID
	name     string
	max      int
	// closeConn drops the socket. Set before the runner is attached.
	closeConn func()
	// helloDone is set once hello has been verified; bigReplies counts
	// calls in flight whose answer may be large (a file, a listing).
	// Together they pick the size of message Kit will read (readLimit).
	helloDone  atomic.Bool
	bigReplies atomic.Int32
	// lastHeard is when bytes last arrived from the runner (unix nanos).
	lastHeard atomic.Int64

	// The rest is guarded by hub.mu.
	conn     *jsonrpc2.Conn // set when hello completes
	ready    bool
	reserved int // slots promised to opens still in flight
	sessions map[uuid.UUID]*session
	rootMode string
	limits   string
}

// hub is the set of runners connected to this process, and the only
// place a session is routed. Every lookup is by tenant: a runner is only
// ever a candidate for the tenant its row belongs to, which Kit read from
// its own database when the runner connected.
type hub struct {
	mu      sync.Mutex
	runners map[uuid.UUID]*liveRunner
}

func newHub() *hub { return &hub{runners: map[uuid.UUID]*liveRunner{}} }

// readLimit is the largest message Kit will read from this runner right
// now: next to nothing before hello, MaxControlBytes normally, and the
// file-sized MaxMessageBytes only while Kit is waiting for a file or a
// listing it asked for.
func (lr *liveRunner) readLimit() int64 {
	switch {
	case !lr.helloDone.Load():
		return 64 << 10
	case lr.bigReplies.Load() > 0:
		return proto.MaxMessageBytes
	default:
		return proto.MaxControlBytes
	}
}

// attachReady makes a connection whose hello was verified the runner's
// connection, ready for sessions. It returns the one it replaces, if any:
// a runner holds one socket, and a new verified one wins.
func (h *hub) attachReady(lr *liveRunner, conn *jsonrpc2.Conn, rootMode, limits string) (old *liveRunner) {
	h.mu.Lock()
	defer h.mu.Unlock()
	old = h.runners[lr.id]
	h.runners[lr.id] = lr
	lr.conn, lr.rootMode, lr.limits = conn, rootMode, limits
	lr.ready = true
	lr.helloDone.Store(true)
	return old
}

// bounded reports whether a runner may be given sessions: it must cap
// their memory, CPU and process count. A runner in host-root mode is a
// development runner and is let off.
func (lr *liveRunner) bounded() bool {
	return lr.limits == "systemd" || lr.rootMode == "host"
}

// detach removes a connection and returns the sessions that were on it.
// current reports whether lr was still the runner's registered connection.
func (h *hub) detach(lr *liveRunner) (sessions []*session, current bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.runners[lr.id] == lr {
		delete(h.runners, lr.id)
		current = true
	}
	for _, s := range lr.sessions {
		sessions = append(sessions, s)
	}
	lr.sessions = map[uuid.UUID]*session{}
	lr.ready = false
	return sessions, current
}

func (h *hub) isReady(lr *liveRunner) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return lr.ready
}

func (h *hub) get(id uuid.UUID) *liveRunner {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runners[id]
}

// reserve picks the least-loaded ready runner of the tenant with a free
// slot, skipping those already tried, and holds a slot on it. nil means
// there is none; full then says whether that is because a usable runner
// is online with every slot taken, which passes, rather than because
// there is no usable runner at all. A runner without resource limits is
// never picked (see bounded): limits fail closed.
func (h *hub) reserve(tenantID uuid.UUID, skip map[uuid.UUID]bool) (lr *liveRunner, conn *jsonrpc2.Conn, full bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var best *liveRunner
	for _, lr := range h.runners {
		if lr.tenantID != tenantID || !lr.ready || skip[lr.id] || !lr.bounded() {
			continue
		}
		load := len(lr.sessions) + lr.reserved
		if load >= lr.max {
			full = true
			continue
		}
		if best == nil || load < len(best.sessions)+best.reserved {
			best = lr
		}
	}
	if best == nil {
		return nil, nil, full
	}
	best.reserved++
	return best, best.conn, false
}

// release gives back a reserved slot; with a session, the slot becomes
// that session's. It reports false if the runner disconnected meanwhile.
func (h *hub) release(lr *liveRunner, s *session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	lr.reserved--
	if s == nil {
		return true
	}
	if !lr.ready {
		return false
	}
	lr.sessions[s.id] = s
	return true
}

func (h *hub) forget(lr *liveRunner, id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(lr.sessions, id)
}

// liveInfo is what a listing shows about a connected runner.
type liveInfo struct {
	sessions int
	rootMode string
	limits   string
}

func (h *hub) info(tenantID uuid.UUID) map[uuid.UUID]liveInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[uuid.UUID]liveInfo{}
	for id, lr := range h.runners {
		if lr.tenantID == tenantID && lr.ready {
			out[id] = liveInfo{sessions: len(lr.sessions), rootMode: lr.rootMode, limits: lr.limits}
		}
	}
	return out
}

func (h *hub) all() []*liveRunner {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*liveRunner, 0, len(h.runners))
	for _, lr := range h.runners {
		out = append(out, lr)
	}
	return out
}
