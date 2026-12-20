package sandbox

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// A runner is a machine the tenant controls, so everything it sends is
// treated as hostile input: this handler bounds how much work a runner
// can make Kit do, and runner_sandbox.go checks every answer it gives.

// kitHandler answers the calls a runner makes on Kit. Handle runs inline
// on the connection's read loop.
type kitHandler struct {
	svc   *Service
	lr    *liveRunner
	key   ed25519.PublicKey // the runner's, from Kit's own database
	nonce string            // what this connection's hello must sign
	// helloSeen makes hello a once-per-connection call.
	helloSeen atomic.Bool
	// calls limits pings (and unknown methods): a runner pings every 15 s.
	calls *bucket
}

// Handle implements jsonrpc2.Handler.
func (h *kitHandler) Handle(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) {
	switch req.Method {
	case proto.MethodExecOutput:
		// Live output is not consumed yet (the exec result carries it
		// all), so it is dropped here at no cost beyond parsing it.
	case proto.MethodHello:
		if !h.helloSeen.CompareAndSwap(false, true) {
			if h.calls.allow() {
				h.reply(ctx, conn, req, nil, &jsonrpc2.Error{Code: jsonrpc2.CodeInvalidRequest, Message: "hello was already sent on this connection"})
			}
			return
		}
		// hello touches the database and calls back to the runner, so it
		// must not hold the read loop. It is the only goroutine a
		// connection can start, and it can start it once.
		go func() {
			res, rerr, refused := h.hello(ctx, conn, req)
			h.reply(ctx, conn, req, res, rerr)
			if refused {
				// After the reply, so the runner's log says why.
				h.lr.closeConn()
			}
		}()
	case proto.MethodPing:
		// A socket that has not said hello gets a few "say hello first"
		// answers and then silence: an error reply is work too, and that
		// socket has proved nothing yet.
		if !h.svc.hub.isReady(h.lr) && !h.calls.allow() {
			return
		}
		h.reply(ctx, conn, req, struct{}{}, h.ping(ctx))
	default:
		if h.calls.allow() {
			h.reply(ctx, conn, req, nil, &jsonrpc2.Error{Code: jsonrpc2.CodeMethodNotFound, Message: "unknown method"})
		}
	}
}

func (h *kitHandler) reply(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request, result any, rerr *jsonrpc2.Error) {
	if req.Notif {
		return
	}
	if rerr != nil {
		_ = conn.ReplyWithError(ctx, req.ID, rerr)
		return
	}
	_ = conn.Reply(ctx, req.ID, result)
}

func (h *kitHandler) ping(ctx context.Context) *jsonrpc2.Error {
	if !h.svc.hub.isReady(h.lr) {
		return &jsonrpc2.Error{Code: jsonrpc2.CodeInvalidRequest, Message: "say hello first"}
	}
	if !h.calls.allow() {
		return &jsonrpc2.Error{Code: proto.CodeBusy, Message: "pinging too fast"}
	}
	bctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := h.svc.presence.Beat(bctx, h.lr.tenantID, h.lr.id); err != nil {
		slog.Warn("runner presence", "error", err)
	}
	return nil
}

// hello verifies the peer holds the runner's key, records what the runner
// says about itself, and only then makes the connection the runner's:
// attached to the hub, replacing any older connection. refused means the
// connection is to be dropped once the answer has been sent.
func (h *kitHandler) hello(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) (res any, rerr *jsonrpc2.Error, refused bool) {
	var p proto.HelloParams
	if req.Params == nil || json.Unmarshal(*req.Params, &p) != nil {
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeInvalidParams, Message: "bad hello"}, true
	}
	s, lr := h.svc, h.lr
	sig, err := base64.StdEncoding.DecodeString(p.Proof)
	if err != nil || !ed25519.Verify(h.key, proto.HelloProofMessage(lr.id.String(), h.nonce), sig) {
		slog.Warn("sandbox runner connection refused: hello did not prove its key", "runner", lr.name, "tenant_id", lr.tenantID)
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeInvalidRequest, Message: "hello does not prove this runner's key; update kit-runner"}, true
	}
	version := safeLabel(p.Version, proto.MaxVersionBytes)
	if tooOld(version, s.opts.MinVersion) {
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeInvalidRequest,
			Message: "runner " + version + " is older than the minimum " + s.opts.MinVersion + "; update kit-runner"}, true
	}
	if err := noteRunnerHello(ctx, s.pool, lr.tenantID, lr.id, safeLabel(p.Hostname, proto.MaxHostnameBytes), version); err != nil {
		slog.Error("sandbox runner hello", "error", err)
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeInternalError, Message: "hello failed"}, true
	}
	if err := s.presence.Beat(ctx, lr.tenantID, lr.id); err != nil {
		slog.Warn("runner presence", "error", err)
	}
	orphans, err := s.reconcile(ctx, lr, orphanIDs(p.Sessions, lr.max))
	if err != nil {
		slog.Error("sandbox runner hello", "error", err)
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeInternalError, Message: "hello failed"}, true
	}
	if old := s.hub.attachReady(lr, conn, knownOr(p.RootMode, "image", "host"), knownOr(p.Limits, "none", "systemd")); old != nil {
		old.closeConn()
	}
	// Only now, with the connection the runner's, do held sessions move
	// to it.
	for _, sess := range s.hub.sessionsOf(lr.id) {
		sess.attach(lr, conn)
	}
	slog.Info("sandbox runner connected", "runner", lr.name, "tenant_id", lr.tenantID)
	go closeOrphans(conn, orphans)
	return proto.HelloResult{
		Name: lr.name, MaxSessions: lr.max, LatestVersion: s.dist.version(),
	}, nil, false
}

// orphanIDs is the part of a runner's session list Kit will act on: no
// more than the runner can hold, and only well-formed ids.
func orphanIDs(ids []string, maxSessions int) []string {
	out := make([]string, 0, maxSessions)
	for _, id := range ids {
		if len(out) >= maxSessions {
			break
		}
		if proto.CanonicalUUID(id) {
			out = append(out, id)
		}
	}
	return out
}

// knownOr returns v if it is one of known, else known[0].
func knownOr(v string, known ...string) string {
	if slices.Contains(known, v) {
		return v
	}
	return known[0]
}

// safeLabel makes a string a runner sent about itself (its hostname, its
// version) safe to store and to show: clipped to n bytes, and reduced to
// the characters real hostnames and versions are made of. These strings
// are printed by list_runners into an admin's LLM conversation, so a
// runner must not be able to put sentences there.
func safeLabel(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case r == '.' || r == '-' || r == '_' || r == '+':
			return r
		default:
			return '?'
		}
	}, s)
}

// closeOrphans tells the runner to destroy sessions it still holds that no
// Kit process is driving any more.
func closeOrphans(conn *jsonrpc2.Conn, ids []string) {
	for _, id := range ids {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = conn.Call(ctx, proto.MethodSessionClose, proto.SessionParams{SessionID: id}, nil)
		cancel()
	}
}

// bucket is a small token bucket: burst calls at once, one more per every.
type bucket struct {
	mu     sync.Mutex
	tokens float64
	burst  float64
	every  time.Duration
	last   time.Time
}

func newBucket(burst int, every time.Duration) *bucket {
	return &bucket{tokens: float64(burst), burst: float64(burst), every: every, last: time.Now()}
}

func (b *bucket) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.tokens = min(b.burst, b.tokens+float64(now.Sub(b.last))/float64(b.every))
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
