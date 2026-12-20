package runner

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// ErrRevoked means Kit refused the runner's key for good. Retrying is
// pointless; the process exits and an admin registers it again.
var ErrRevoked = errors.New("this runner has been revoked by Kit")

// ErrRestart means a new binary is in place and the process should exit
// so systemd starts it.
var ErrRestart = errors.New("runner updated; restarting")

// Config is how a runner is started.
type Config struct {
	StateDir string
	Version  string
	// HostRoot selects RootHost: development and tests only.
	HostRoot bool
	// Limits chooses how per-session limits are applied.
	Limits LimitsMode
	// BwrapPath overrides the bwrap found on PATH (tests).
	BwrapPath string
	// UpdateKey verifies self-updates; nil disables them.
	UpdateKey ed25519.PublicKey
	// ExePath is the binary a self-update replaces; os.Executable() when
	// empty.
	ExePath string
	// AllowInsecure permits a plain-http Kit that is not on this machine
	// (--insecure-dev).
	AllowInsecure bool
	// UpdateRetry is how long to leave self-update alone after a failed
	// attempt (6 h when zero).
	UpdateRetry time.Duration
	Logger      *slog.Logger
	// BackoffMin and BackoffMax bound the reconnect delay (1 s and 60 s
	// when zero).
	BackoffMin, BackoffMax time.Duration
	// Grace is how long sessions are kept with no connection to Kit
	// before they are destroyed (proto.GraceSeconds when zero).
	Grace time.Duration
}

// Runner is one kit-runner process.
type Runner struct {
	cfg  Config
	id   *Identity
	key  ed25519.PrivateKey
	bw   *bwrapper
	mgr  *manager
	out  *outbox
	log  *slog.Logger
	http *http.Client

	mu      sync.Mutex
	cancels map[string]context.CancelFunc // running requests by id
	// updateFailed is when self-update last failed; see maybeUpdate.
	updateFailed time.Time
	// orphaned fires when Kit has been away for the whole grace period:
	// nobody is driving the sessions, so they are destroyed. Armed when a
	// connection ends, stopped by the next hello.
	orphaned *time.Timer
}

// New loads the identity and checks the sandbox can be built.
func New(cfg Config) (*Runner, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Limits == "" {
		cfg.Limits = LimitsAuto
	}
	id, err := LoadIdentity(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	key, err := id.Key()
	if err != nil {
		return nil, err
	}
	if err := CheckKitURL(id.URL, cfg.AllowInsecure); err != nil {
		return nil, err
	}
	bw, err := newBwrapper(cfg.BwrapPath, cfg.Limits)
	if err != nil {
		return nil, err
	}
	r := &Runner{
		cfg: cfg, id: id, key: key, bw: bw, log: cfg.Logger,
		http: &http.Client{}, cancels: map[string]context.CancelFunc{}, out: newOutbox(),
	}
	if r.cfg.Grace <= 0 {
		r.cfg.Grace = proto.GraceSeconds * time.Second
	}
	images := &imageCache{dir: filepath.Join(cfg.StateDir, "images"), fetch: r.fetchImage}
	r.mgr, err = newManager(cfg.StateDir, bw, images, cfg.HostRoot, cfg.Logger)
	if err != nil {
		return nil, err
	}
	r.mgr.onClose = r.out.drop
	if bw.systemdRun == "" {
		r.log.Warn("per-session CPU, memory and process limits are OFF: systemd user scopes are not available")
	}
	if cfg.HostRoot {
		r.log.Warn("running with --host-root: sandboxes see this machine's /usr read-only (development mode)")
	}
	return r, nil
}

// Identity returns the runner's registered identity.
func (r *Runner) Identity() *Identity { return r.id }

// SessionDir is where a session's /workspace lives on the host (tests).
func (r *Runner) SessionDir(id string) string { return filepath.Join(r.mgr.root, id) }

func (r *Runner) limitsLabel() string {
	if r.bw.systemdRun == "" {
		return "none"
	}
	return "systemd"
}

func (r *Runner) rootMode() RootMode {
	if r.cfg.HostRoot {
		return RootHost
	}
	return RootImage
}

// token signs a short-lived JWT with the runner's key. It is the only
// credential ever sent to Kit; the key itself stays here.
func (r *Runner) token() (string, error) {
	now := time.Now()
	claims := jwt.MapClaims{
		"sub": r.id.RunnerID,
		"tid": r.id.TenantID,
		"aud": proto.JWTAudience,
		"iat": now.Unix(),
		"exp": now.Add(proto.JWTLifetimeSeconds * time.Second).Unix(),
		"jti": uuid.NewString(),
	}
	return jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(r.key)
}

// Run connects and serves until ctx ends, reconnecting with backoff from
// 1 s to 60 s with jitter. Sessions survive a dropped connection for the
// grace period; they end on close, at their TTL, when Kit stays away
// longer than the grace period, or when Run returns.
func (r *Runner) Run(ctx context.Context) error {
	defer r.mgr.closeAll()
	lo, hi := r.cfg.BackoffMin, r.cfg.BackoffMax
	if lo <= 0 {
		lo = time.Second
	}
	if hi <= 0 {
		hi = 60 * time.Second
	}
	delay := lo
	for {
		connected, err := r.connectOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		r.armOrphanTimer()
		if errors.Is(err, ErrRevoked) || errors.Is(err, ErrRestart) {
			return err
		}
		if connected {
			delay = lo
		}
		r.log.Warn("disconnected from Kit; reconnecting", "error", err, "in", delay)
		// Jitter: between half the delay and the whole of it.
		wait := delay/2 + time.Duration(rand.Int64N(int64(delay/2)+1))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		delay = min(delay*2, hi)
	}
}

// armOrphanTimer starts the grace period after a connection ends. If no
// hello succeeds before it runs out, every session is destroyed: Kit is
// not coming back for them in time, and a sandbox nobody drives must not
// hold a slot, disk or a running process. The first drop arms it; later
// failed attempts do not push it back.
func (r *Runner) armOrphanTimer() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.orphaned != nil {
		return
	}
	r.orphaned = time.AfterFunc(r.cfg.Grace, func() {
		if n := len(r.mgr.ids()); n > 0 {
			r.log.Warn("Kit has been unreachable for the grace period; destroying sessions", "sessions", n, "grace", r.cfg.Grace)
		}
		r.mgr.closeAll()
	})
}

func (r *Runner) stopOrphanTimer() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.orphaned != nil {
		r.orphaned.Stop()
		r.orphaned = nil
	}
}

// DropSessions destroys every session, as the runner restarting does.
// For tests.
func (r *Runner) DropSessions() { r.mgr.closeAll() }

// Sessions lists the ids of the sessions the runner holds (tests).
func (r *Runner) Sessions() []string { return r.mgr.ids() }

// dial opens the socket. nonce is Kit's challenge for this connection,
// which hello must answer with a signature.
func (r *Runner) dial(ctx context.Context) (ws *websocket.Conn, nonce string, err error) {
	tok, err := r.token()
	if err != nil {
		return nil, "", fmt.Errorf("signing connect token: %w", err)
	}
	u, err := url.Parse(r.id.URL + proto.PathStream)
	if err != nil {
		return nil, "", fmt.Errorf("parsing Kit URL: %w", err)
	}
	u.Scheme = strings.Replace(u.Scheme, "http", "ws", 1)
	dialer := websocket.Dialer{HandshakeTimeout: 20 * time.Second, Proxy: http.ProxyFromEnvironment}
	ws, resp, err := dialer.DialContext(ctx, u.String(), http.Header{"Authorization": {"Bearer " + tok}})
	if err != nil {
		if resp != nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if resp.StatusCode == http.StatusForbidden {
				return nil, "", fmt.Errorf("%w: %s", ErrRevoked, strings.TrimSpace(string(body)))
			}
			return nil, "", fmt.Errorf("connection refused by Kit (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return nil, "", fmt.Errorf("dialing Kit: %w", err)
	}
	return ws, resp.Header.Get(proto.NonceHeader), nil
}

// connectOnce holds one connection until it drops. connected reports
// whether the hello went through, which resets the backoff.
func (r *Runner) connectOnce(ctx context.Context) (connected bool, err error) {
	ws, nonce, err := r.dial(ctx)
	if err != nil {
		return false, err
	}
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn := jsonrpc2.NewConn(connCtx, proto.NewStream(ws), jsonrpc2.AsyncHandler(jsonrpc2.HandlerWithError(r.handle)))
	defer conn.Close()

	hello, err := r.hello(connCtx, conn, nonce)
	if err != nil {
		return false, fmt.Errorf("hello: %w", err)
	}
	r.stopOrphanTimer()
	r.mgr.setMax(hello.MaxSessions)
	r.log.Info("connected to Kit", "name", hello.Name, "max_sessions", hello.MaxSessions,
		"root", r.rootMode(), "limits", r.limitsLabel())
	if r.maybeUpdate(connCtx, hello.LatestVersion) {
		return true, ErrRestart
	}

	ping := time.NewTicker(proto.PingIntervalSeconds * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return true, nil
		case <-conn.DisconnectNotify():
			return true, errors.New("connection closed")
		case <-ping.C:
			pctx, stop := context.WithTimeout(connCtx, proto.PingIntervalSeconds*time.Second)
			err := conn.Call(pctx, proto.MethodPing, struct{}{}, nil)
			stop()
			if err != nil {
				return true, fmt.Errorf("ping: %w", err)
			}
		}
	}
}

func (r *Runner) hello(ctx context.Context, conn *jsonrpc2.Conn, nonce string) (*proto.HelloResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	host, _ := hostname()
	var res proto.HelloResult
	err := conn.Call(ctx, proto.MethodHello, proto.HelloParams{
		Version:  r.cfg.Version,
		Hostname: host,
		Arch:     runtime.GOARCH,
		RootMode: string(r.rootMode()),
		Limits:   r.limitsLabel(),
		Sessions: r.mgr.ids(),
		Proof:    base64.StdEncoding.EncodeToString(ed25519.Sign(r.key, proto.HelloProofMessage(r.id.RunnerID, nonce))),
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}
