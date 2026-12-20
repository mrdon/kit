package sandbox

import (
	"sync"
	"sync/atomic"
	"time"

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
	rootMode string
	limits   string
}

// hub is the set of runners connected to this process, and the only
// place a session is routed. Every lookup is by tenant: a runner is only
// ever a candidate for the tenant its row belongs to, which Kit read from
// its own database when the runner connected.
//
// Sessions are kept by the hub, not by a connection: a session outlives
// the socket it was opened on (session_link.go). parked are sessions a
// runner holds that no run in this process is driving: they wait for a
// resumed run to take them (reattach.go). Both count against the
// runner's slots, connected or not.
type hub struct {
	mu       sync.Mutex
	runners  map[uuid.UUID]*liveRunner
	sessions map[uuid.UUID]*session
	parked   map[uuid.UUID]*parkedSession
}

// parkedSession is a session on a runner waiting for an owner.
type parkedSession struct {
	id       uuid.UUID
	tenantID uuid.UUID
	runnerID uuid.UUID
	timer    *time.Timer // destroys it if nobody comes
}

func newHub() *hub {
	return &hub{
		runners:  map[uuid.UUID]*liveRunner{},
		sessions: map[uuid.UUID]*session{},
		parked:   map[uuid.UUID]*parkedSession{},
	}
}

// loadLocked is how many of a runner's slots are spoken for.
func (h *hub) loadLocked(lr *liveRunner) int {
	n := lr.reserved
	for _, s := range h.sessions {
		if s.runnerID == lr.id {
			n++
		}
	}
	for _, p := range h.parked {
		if p.runnerID == lr.id {
			n++
		}
	}
	return n
}

// sessionsOf lists the sessions this process drives on a runner.
func (h *hub) sessionsOf(runnerID uuid.UUID) []*session {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*session
	for _, s := range h.sessions {
		if s.runnerID == runnerID {
			out = append(out, s)
		}
	}
	return out
}

// forgetSession frees a session's slot, if s is still the one holding it.
func (h *hub) forgetSession(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.id] == s {
		delete(h.sessions, s.id)
	}
}

// park records a session a runner holds that nobody here is driving.
// onTimeout runs if it is still parked after wait.
func (h *hub) park(p *parkedSession, wait time.Duration, onTimeout func(*parkedSession)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[p.id] != nil {
		return
	}
	if old := h.parked[p.id]; old != nil {
		old.timer.Stop()
	}
	p.timer = time.AfterFunc(wait, func() { onTimeout(p) })
	h.parked[p.id] = p
}

// unpark removes a parked session and reports whether p was parked.
func (h *hub) unpark(p *parkedSession) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.parked[p.id] != p {
		return false
	}
	p.timer.Stop()
	delete(h.parked, p.id)
	return true
}

// unparkExcept drops a runner's parked sessions that it no longer
// holds: keep is what it listed in hello.
func (h *hub) unparkExcept(runnerID uuid.UUID, keep map[uuid.UUID]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, p := range h.parked {
		if p.runnerID == runnerID && !keep[id] {
			p.timer.Stop()
			delete(h.parked, id)
		}
	}
}

// take gives a parked session of a tenant to a new owner: it is bound to
// its runner's current connection and becomes one of this process's
// sessions. A session this process already drives is taken from its old
// holder, which is cut off from it. nil means the session is not here
// (the runner has not said it holds it) or its runner is away.
func (h *hub) take(tenantID, runnerID, id uuid.UUID, build func(lr *liveRunner, conn *jsonrpc2.Conn) *session) (taken, old *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, cur := h.parked[id], h.sessions[id]
	switch {
	case p != nil && p.tenantID == tenantID && p.runnerID == runnerID:
	case cur != nil && cur.tenantID == tenantID && cur.runnerID == runnerID:
	default:
		return nil, nil
	}
	lr := h.runners[runnerID]
	if lr == nil || !lr.ready || lr.tenantID != tenantID {
		return nil, nil
	}
	if p != nil {
		p.timer.Stop()
		delete(h.parked, id)
	}
	taken = build(lr, lr.conn)
	h.sessions[id] = taken
	return taken, cur
}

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

// detach removes a connection. current reports whether lr was still the
// runner's registered connection.
func (h *hub) detach(lr *liveRunner) (current bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.runners[lr.id] == lr {
		delete(h.runners, lr.id)
		current = true
	}
	lr.ready = false
	return current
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
	bestLoad := 0
	for _, lr := range h.runners {
		if lr.tenantID != tenantID || !lr.ready || skip[lr.id] || !lr.bounded() {
			continue
		}
		load := h.loadLocked(lr)
		if load >= lr.max {
			full = true
			continue
		}
		if best == nil || load < bestLoad {
			best, bestLoad = lr, load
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
	h.sessions[s.id] = s
	return true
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
			out[id] = liveInfo{sessions: h.loadLocked(lr) - lr.reserved, rootMode: lr.rootMode, limits: lr.limits}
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

func (h *hub) allSessions() []*session {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*session, 0, len(h.sessions))
	for _, s := range h.sessions {
		out = append(out, s)
	}
	return out
}

// clearParked forgets every parked session without touching it.
func (h *hub) clearParked() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, p := range h.parked {
		p.timer.Stop()
		delete(h.parked, id)
	}
}
