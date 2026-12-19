package sandbox

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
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
	// gorilla clears the server's read and write deadlines on hijack, so
	// the socket outlives http.Server's WriteTimeout.
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade has already answered
	}
	s.serve(runner, ws)
}

// serve runs one runner connection to its end.
func (s *Service) serve(runner *Runner, ws *websocket.Conn) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	lr := &liveRunner{
		id: runner.ID, tenantID: runner.TenantID, name: runner.Name, max: runner.MaxSessions,
		sessions:  map[uuid.UUID]*session{},
		closeConn: func() { once.Do(func() { _ = ws.Close() }) },
	}
	h := &kitHandler{svc: s, lr: lr}
	conn := jsonrpc2.NewConn(ctx, proto.NewStream(ws),
		jsonrpc2.AsyncHandler(jsonrpc2.HandlerWithError(h.handle).SuppressErrClosed()),
		jsonrpc2.SetLogger(quietLogger{}))
	if old := s.hub.attach(lr); old != nil {
		old.closeConn()
	}
	defer s.disconnect(lr, conn)
	slog.Info("sandbox runner connected", "runner", lr.name, "tenant_id", lr.tenantID)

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
		slog.Warn("sandbox runner did not answer ping", "runner", lr.name, "error", err)
		return false
	}
	revoked, err := touchRunner(ctx, s.pool, lr.tenantID, lr.id)
	if err != nil {
		slog.Error("checking runner", "runner", lr.name, "error", err)
		return true
	}
	if revoked {
		slog.Info("cutting off revoked sandbox runner", "runner", lr.name)
		return false
	}
	if err := s.presence.Beat(ctx, lr.tenantID, lr.id); err != nil {
		slog.Warn("runner presence", "error", err)
	}
	return true
}

// disconnect cleans up after a connection: its sessions are lost (R3 will
// hold them through a grace period instead).
func (s *Service) disconnect(lr *liveRunner, conn *jsonrpc2.Conn) {
	_ = conn.Close()
	lr.closeConn()
	sessions, current := s.hub.detach(lr)
	for _, sess := range sessions {
		sess.lost.Store(true)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !current {
		return // a newer connection took over; it owns presence now
	}
	if err := loseRunnerSessions(ctx, s.pool, lr.tenantID, lr.id); err != nil {
		slog.Error("sandbox runner disconnect", "error", err)
	}
	if err := s.presence.Drop(ctx, lr.tenantID, lr.id); err != nil {
		slog.Warn("runner presence", "error", err)
	}
	slog.Info("sandbox runner disconnected", "runner", lr.name, "tenant_id", lr.tenantID, "sessions_lost", len(sessions))
}

// cut drops a runner's socket if it is connected to this process.
func (s *Service) cut(runnerID uuid.UUID) {
	if lr := s.hub.get(runnerID); lr != nil {
		lr.closeConn()
	}
}

// quietLogger drops jsonrpc2's own log lines; failures surface as errors
// where they matter.
type quietLogger struct{}

func (quietLogger) Printf(string, ...any) {}

// kitHandler answers the calls a runner makes on Kit.
type kitHandler struct {
	svc *Service
	lr  *liveRunner
}

func (h *kitHandler) handle(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) (any, error) {
	switch req.Method {
	case proto.MethodHello:
		return h.hello(ctx, conn, req)
	case proto.MethodPing:
		if err := h.svc.presence.Beat(ctx, h.lr.tenantID, h.lr.id); err != nil {
			slog.Warn("runner presence", "error", err)
		}
		return struct{}{}, nil
	case proto.MethodExecOutput:
		// Live output is not consumed yet; the exec result carries it all.
		return nil, nil //nolint:nilnil // a notification has no reply
	default:
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeMethodNotFound, Message: "unknown method " + req.Method}
	}
}

func (h *kitHandler) hello(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) (any, error) {
	var p proto.HelloParams
	if req.Params == nil || json.Unmarshal(*req.Params, &p) != nil {
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeInvalidParams, Message: "bad hello"}
	}
	s, lr := h.svc, h.lr
	if tooOld(p.Version, s.opts.MinVersion) {
		defer lr.closeConn()
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeInvalidRequest,
			Message: "runner " + p.Version + " is older than the minimum " + s.opts.MinVersion + "; update kit-runner"}
	}
	if err := noteRunnerHello(ctx, s.pool, lr.tenantID, lr.id, p.Hostname, p.Version); err != nil {
		return nil, err
	}
	// Sessions recorded as open on this runner belong to a connection
	// that is gone (this process restarted, or the socket dropped).
	if err := loseRunnerSessions(ctx, s.pool, lr.tenantID, lr.id); err != nil {
		return nil, err
	}
	if err := s.presence.Beat(ctx, lr.tenantID, lr.id); err != nil {
		slog.Warn("runner presence", "error", err)
	}
	s.hub.markReady(lr, conn, p.RootMode, p.Limits)
	go closeOrphans(conn, p.Sessions)
	return proto.HelloResult{
		Name: lr.name, MaxSessions: lr.max, LatestVersion: s.dist.version(),
	}, nil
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
