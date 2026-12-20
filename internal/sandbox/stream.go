package sandbox

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// errRunnerRevoked distinguishes "your key is no longer welcome" (403,
// the runner stops for good) from "that is not a valid token" (401).
var errRunnerRevoked = errors.New("runner revoked")

// runnerClaims are the claims of a runner's connect token.
type runnerClaims struct {
	TenantID string `json:"tid"`
	jwt.RegisteredClaims
}

// authenticate checks a runner's signed token and returns its row. The
// token names a runner and tenant; that only selects which row to verify
// against. What authenticates is the signature, which must be made with
// the private key whose public half Kit stored at registration.
func (s *Service) authenticate(r *http.Request) (*Runner, error) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		return nil, errors.New("missing bearer token")
	}
	var runner *Runner
	claims := &runnerClaims{}
	_, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) {
		runnerID, err1 := uuid.Parse(claims.Subject)
		tenantID, err2 := uuid.Parse(claims.TenantID)
		if err1 != nil || err2 != nil {
			return nil, errors.New("token names no runner")
		}
		row, err := getRunner(r.Context(), s.pool, tenantID, runnerID)
		if err != nil {
			return nil, err
		}
		if row == nil || len(row.PublicKey) != ed25519.PublicKeySize {
			return nil, errors.New("unknown runner")
		}
		runner = row
		return ed25519.PublicKey(row.PublicKey), nil
	},
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithAudience(proto.JWTAudience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(30*time.Second),
	)
	if err != nil {
		return nil, errors.New("invalid runner token")
	}
	// A runner may not mint itself a long-lived token: a captured one
	// must die within minutes.
	lifetime := (proto.JWTLifetimeSeconds + 60) * time.Second
	if claims.ExpiresAt == nil || time.Until(claims.ExpiresAt.Time) > lifetime {
		return nil, errors.New("runner token lives too long")
	}
	if runner.RevokedAt != nil {
		return nil, errRunnerRevoked
	}
	return runner, nil
}

// authFail writes the right refusal for an authenticate error.
func authFail(w http.ResponseWriter, err error) {
	if errors.Is(err, errRunnerRevoked) {
		http.Error(w, "runner revoked", http.StatusForbidden)
		return
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

var upgrader = websocket.Upgrader{
	HandshakeTimeout: 15 * time.Second,
	// Runners are not browsers and send no Origin; a request that does
	// carry one is a web page, which has no business here.
	CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == "" },
}

// handleStream is GET /runner/stream: the one long-lived socket per runner.
func (s *Service) handleStream(w http.ResponseWriter, r *http.Request) {
	if s.presence == nil {
		http.Error(w, "sandbox runners are not enabled on this Kit (REDIS_URL is not set)", http.StatusServiceUnavailable)
		return
	}
	runner, err := s.authenticate(r)
	if err != nil {
		authFail(w, err)
		return
	}
	// The token got the socket open and nothing more. It is a bearer
	// credential, valid for minutes, so a captured copy would otherwise
	// be enough to take the real runner's place. The peer must sign this
	// nonce in hello before it is attached or displaces anything.
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		http.Error(w, "no randomness", http.StatusInternalServerError)
		return
	}
	nonce := hex.EncodeToString(raw)
	// gorilla clears the server's read and write deadlines on hijack, so
	// the socket outlives http.Server's WriteTimeout.
	ws, err := upgrader.Upgrade(w, r, http.Header{proto.NonceHeader: {nonce}})
	if err != nil {
		return // Upgrade has already answered
	}
	s.serve(runner, ws, nonce)
}

// serve runs one runner connection to its end. The connection is not in
// the hub, and so gets no sessions and replaces no other connection, until
// its hello proves possession of the runner's key (kitHandler.hello).
func (s *Service) serve(runner *Runner, ws *websocket.Conn, nonce string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	lr := &liveRunner{
		id: runner.ID, tenantID: runner.TenantID, name: runner.Name, max: runner.MaxSessions,
		closeConn: func() { once.Do(func() { _ = ws.Close() }) },
	}
	h := &kitHandler{svc: s, lr: lr, key: ed25519.PublicKey(runner.PublicKey), nonce: nonce, calls: newBucket(10, time.Second)}
	// The handler is called inline from the read loop: one message at a
	// time, no goroutine per message for a runner to pile up.
	heard := func() { lr.lastHeard.Store(time.Now().UnixNano()) }
	conn := jsonrpc2.NewConn(ctx, proto.NewLimitedStream(ws, lr.readLimit, heard), h, jsonrpc2.SetLogger(quietLogger{}))
	defer s.disconnect(lr, conn)

	helloBy := time.NewTimer(s.opts.HelloTimeout)
	defer helloBy.Stop()
	tick := time.NewTicker(s.opts.PingInterval)
	defer tick.Stop()
	for {
		select {
		case <-conn.DisconnectNotify():
			return
		case <-helloBy.C:
			if !s.hub.isReady(lr) {
				return
			}
		case <-tick.C:
			if s.hub.isReady(lr) && !s.heartbeat(ctx, lr, conn) {
				return
			}
		}
	}
}

// heartbeat pings the runner and re-reads its row, so a runner revoked
// from another Kit process is still cut off within one interval. It
// reports whether the connection should stay.
func (s *Service) heartbeat(ctx context.Context, lr *liveRunner, conn *jsonrpc2.Conn) bool {
	pctx, cancel := context.WithTimeout(ctx, s.opts.PingInterval)
	defer cancel()
	if err := conn.Call(pctx, proto.MethodPing, struct{}{}, nil); err != nil {
		// A ping's answer queues behind whatever the runner is already
		// sending, a large file for one. Bytes arriving are as good a
		// sign of life as a pong; a stalled transfer is caught by the
		// stream's own silence timeout.
		quiet := time.Since(time.Unix(0, lr.lastHeard.Load()))
		if ctx.Err() != nil || quiet > s.opts.PingInterval {
			slog.Warn("sandbox runner did not answer ping", "runner", lr.name, "error", err)
			return false
		}
	}
	revoked, err := touchRunner(ctx, s.pool, lr.tenantID, lr.id)
	if err != nil {
		slog.Error("checking runner", "runner", lr.name, "error", err)
		return true
	}
	if revoked {
		slog.Info("cutting off revoked sandbox runner", "runner", lr.name)
		s.loseRunner(lr.id)
		return false
	}
	if err := s.presence.Beat(ctx, lr.tenantID, lr.id); err != nil {
		slog.Warn("runner presence", "error", err)
	}
	return true
}

// disconnect cleans up after a connection. Its sessions are not lost:
// they are held for the grace period, for the runner to come back and
// say it still has them (kitHandler.hello). Calls on them wait meanwhile.
func (s *Service) disconnect(lr *liveRunner, conn *jsonrpc2.Conn) {
	_ = conn.Close()
	lr.closeConn()
	if !s.hub.detach(lr) {
		// Never attached (no valid hello), or a newer connection took
		// over and owns the sessions and presence now.
		return
	}
	held := 0
	since := time.Now()
	for _, sess := range s.hub.sessionsOf(lr.id) {
		if sess.away(conn, since) {
			held++
		}
	}
	if held > 0 {
		time.AfterFunc(s.opts.Grace, func() { s.graceOver(lr.id, since) })
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.presence.Drop(ctx, lr.tenantID, lr.id); err != nil {
		slog.Warn("runner presence", "error", err)
	}
	slog.Info("sandbox runner disconnected", "runner", lr.name, "tenant_id", lr.tenantID, "sessions_held", held)
}

// graceOver loses the sessions of a runner that have been without a
// connection since the disconnect at since: the grace period ran out.
func (s *Service) graceOver(runnerID uuid.UUID, since time.Time) {
	for _, sess := range s.hub.sessionsOf(runnerID) {
		if sess.stillAway(since) {
			slog.Warn("sandbox session lost: its runner did not come back in time", "session", sess.id, "tenant_id", sess.tenantID)
			sess.markLost()
		}
	}
}

// cut drops a runner's socket if it is connected to this process.
func (s *Service) cut(runnerID uuid.UUID) {
	if lr := s.hub.get(runnerID); lr != nil {
		lr.closeConn()
	}
}

// CutAll drops every runner's socket, as a network failure would. The
// runners reconnect on their own; their sessions are held meanwhile.
func (s *Service) CutAll() {
	for _, lr := range s.hub.all() {
		lr.closeConn()
	}
}

// cutRevoked cuts off a runner that was revoked. Its sessions are lost
// at once: a revoked runner gets no grace period to come back in.
func (s *Service) cutRevoked(runnerID uuid.UUID) {
	s.loseRunner(runnerID)
	s.cut(runnerID)
}

func (s *Service) loseRunner(runnerID uuid.UUID) {
	for _, sess := range s.hub.sessionsOf(runnerID) {
		sess.markLost()
	}
}

// quietLogger drops jsonrpc2's own log lines; failures surface as errors
// where they matter.
type quietLogger struct{}

func (quietLogger) Printf(string, ...any) {}

// tooOld reports whether version is a parseable release older than min.
func tooOld(version, minVersion string) bool {
	if minVersion == "" {
		return false
	}
	v, ok1 := proto.ParseVersion(version)
	m, ok2 := proto.ParseVersion(minVersion)
	if !ok1 || !ok2 {
		return false
	}
	for i := range v {
		if v[i] != m[i] {
			return v[i] < m[i]
		}
	}
	return false
}
