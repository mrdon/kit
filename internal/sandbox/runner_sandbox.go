package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox/proto"
)

// ErrSessionLost is returned by a session whose runner disconnected or
// dropped the session (its TTL ran out). The workspace is gone.
var ErrSessionLost = fmt.Errorf("%w: its runner disconnected or the session expired", agents.ErrSandboxLost)

// ErrSessionClosed is returned by a session after Close.
var ErrSessionClosed = errors.New("sandbox session is closed")

const (
	defaultSessionTTL = 30 * time.Minute
	maxSessionTTL     = 4 * time.Hour
	openTimeout       = 5 * time.Minute // a first open may download the image
	fileTimeout       = 2 * time.Minute
	defaultExec       = 2 * time.Minute
	maxExec           = time.Hour
	// execGrace is how long past a command's own timeout Kit waits for
	// the runner's answer before giving up on the call.
	execGrace = 30 * time.Second
)

// runnerSandbox implements agents.Sandbox on a tenant's connected runners.
type runnerSandbox struct{ svc *Service }

// Open routes a new session to one of the tenant's runners. It never
// waits for a runner to appear or free up, and code is never run
// anywhere else: with no usable runner online it returns
// agents.ErrNoRunner at once, and with runners online but all full,
// agents.ErrRunnersBusy, which the caller may retry.
func (rs *runnerSandbox) Open(ctx context.Context, req agents.SandboxOpenRequest) (agents.SandboxSession, error) {
	if req.TenantID == uuid.Nil {
		return nil, errors.New("opening sandbox: tenant is required")
	}
	s := rs.svc
	if s.draining.Load() {
		return nil, fmt.Errorf("opening sandbox: Kit is restarting: %w", agents.ErrNoRunner)
	}
	tried := map[uuid.UUID]bool{}
	var lastErr error
	busy := false
	for {
		lr, conn, full := s.hub.reserve(req.TenantID, tried)
		if lr == nil {
			switch {
			case lastErr != nil:
				return nil, fmt.Errorf("opening sandbox: %w", lastErr)
			case full || busy:
				return nil, agents.ErrRunnersBusy
			}
			return nil, agents.ErrNoRunner
		}
		sess, err := s.openOn(ctx, lr, conn, req)
		if err == nil {
			return sess, nil
		}
		tried[lr.id] = true
		busy = busy || isBusy(err)
		if !isBusy(err) {
			lastErr = err
			slog.Warn("sandbox runner could not open a session", "runner", lr.name, "error", err)
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("opening sandbox: %w", ctx.Err())
		}
	}
}

func isBusy(err error) bool {
	var re *jsonrpc2.Error
	return errors.As(err, &re) && re.Code == proto.CodeBusy
}

// openOn opens a session on one runner, whose slot is already reserved.
func (s *Service) openOn(ctx context.Context, lr *liveRunner, conn *jsonrpc2.Conn, req agents.SandboxOpenRequest) (*session, error) {
	ttl := req.TTL
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	ttl = min(ttl, maxSessionTTL)
	image, sum, err := s.dist.image(req.Image, s.opts.DefaultImage)
	if err != nil {
		s.hub.release(lr, nil)
		return nil, err
	}
	sess := s.newSession(uuid.New(), req.TenantID, lr, conn)
	row := SessionRow{
		ID: sess.id, TenantID: req.TenantID, RunnerID: lr.id,
		ImageVersion: image, ExpiresAt: time.Now().Add(ttl),
	}
	if req.RunID != uuid.Nil {
		row.RunID = &req.RunID
	}
	if err := insertSession(ctx, s.pool, row, s.owner, s.opts.LeaseTTL); err != nil {
		s.hub.release(lr, nil)
		return nil, err
	}
	octx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	err = conn.Call(octx, proto.MethodSessionOpen, proto.SessionOpenParams{
		SessionID: sess.id.String(), Image: image, ImageSHA256: sum, TTLSeconds: int(ttl.Seconds()),
	}, &proto.SessionOpenResult{}, newReqID())
	if err == nil && !s.hub.release(lr, sess) {
		err = ErrSessionLost
	} else if err != nil {
		s.hub.release(lr, nil)
	}
	if err != nil {
		s.abandon(sess, conn)
		return nil, err
	}
	sess.expireIn(ttl)
	sess.keepLease()
	return sess, nil
}

// abandon cleans up after an open that did not complete. The runner may
// or may not have created the session; closing it is harmless either way.
func (s *Service) abandon(sess *session, conn *jsonrpc2.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = conn.Call(ctx, proto.MethodSessionClose, proto.SessionParams{SessionID: sess.id.String()}, nil)
	if err := endSession(ctx, s.pool, sess.tenantID, sess.id, statusClosed); err != nil {
		slog.Error("sandbox session cleanup", "error", err)
	}
}

// newReqID picks the JSON-RPC id for a call: a fresh string, which is the
// req_id the R3 outbox and replay will key on.
func newReqID() jsonrpc2.CallOption {
	return jsonrpc2.PickID(jsonrpc2.ID{Str: uuid.NewString(), IsString: true})
}

// session is one live workspace on a runner: agents.SandboxSession.
type session struct {
	svc      *Service
	id       uuid.UUID
	tenantID uuid.UUID
	runnerID uuid.UUID

	// mu guards the session's link to its runner (session_link.go).
	mu      sync.Mutex
	lr      *liveRunner
	conn    *jsonrpc2.Conn // nil while the runner is away
	changed chan struct{}  // closed when the link changes
	// awaySince is when the connection last dropped (stillAway).
	awaySince time.Time

	lost atomic.Bool
	// disowned: another owner has the session now, or this process let
	// it go; frozen: this process was halted (session_link.go).
	disowned  atomic.Bool
	frozen    atomic.Bool
	closeOnce sync.Once
	closed    atomic.Bool
	expiry    *time.Timer   // fires expire at expires_at
	done      chan struct{} // closed when the session ends here
	endOnce   sync.Once
}

func (s *Service) newSession(id, tenantID uuid.UUID, lr *liveRunner, conn *jsonrpc2.Conn) *session {
	return &session{
		svc: s, id: id, tenantID: tenantID, runnerID: lr.id, lr: lr, conn: conn,
		changed: make(chan struct{}), done: make(chan struct{}),
	}
}

// expire ends a session that reached expires_at without being closed: it
// is marked lost to its holder, its slot on the runner is freed, and its
// row is closed as expired.
func (s *session) expire() {
	if s.closed.Load() || s.gone() || s.lost.Swap(true) {
		return
	}
	s.end()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := endSession(ctx, s.svc.pool, s.tenantID, s.id, statusExpired); err != nil {
		slog.Error("expiring sandbox session", "error", err)
	}
	lr, conn, _ := s.link()
	s.svc.hub.forgetSession(s)
	slog.Info("sandbox session expired", "session", s.id, "runner", lr.name, "tenant_id", s.tenantID)
	// The runner has its own timer; this covers one whose clock is slow.
	if conn != nil {
		_ = conn.Call(ctx, proto.MethodSessionClose, proto.SessionParams{SessionID: s.id.String()}, nil, newReqID())
	}
}

func (s *session) ID() string { return s.id.String() }

func (s *session) usable() error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if s.lost.Load() {
		return ErrSessionLost
	}
	return nil
}

func (s *session) translate(err error) error {
	var re *jsonrpc2.Error
	switch {
	case err == nil:
		return nil
	case errors.Is(err, jsonrpc2.ErrClosed):
		return errDropped
	case !errors.As(err, &re):
		return err
	}
	// The message is the runner's own words and ends up in front of a
	// model and in logs: it is cut short and stripped first.
	msg := runnerText(re.Message)
	switch re.Code {
	case proto.CodeNoSession:
		s.markLost()
		return ErrSessionLost
	case proto.CodeNotFound:
		return fmt.Errorf("%s: %w", msg, fs.ErrNotExist)
	case proto.CodeBadPath:
		return fmt.Errorf("%s: %w", msg, proto.ErrBadPath)
	default:
		return errors.New(msg)
	}
}

// markLost records that the session's workspace is gone and gives its
// slot on the runner back at once. A holder that never calls Close (it
// crashed, or it gave up on the session) must not keep the slot.
func (s *session) markLost() {
	if s.gone() || s.lost.Swap(true) {
		return
	}
	s.end()
	s.svc.hub.forgetSession(s)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := endSession(ctx, s.svc.pool, s.tenantID, s.id, statusLost); err != nil {
			slog.Error("recording lost sandbox session", "error", err)
		}
	}()
}

// Exec runs cmd in the sandbox, at most once: a dropped connection does
// not run it again, and its result is fetched from the runner's outbox
// when the runner is back. If ctx ends first the runner is told to kill
// the command. The command runs in the sandbox or not at all.
func (s *session) Exec(ctx context.Context, cmd string, timeout time.Duration) (agents.SandboxExecResult, error) {
	if timeout <= 0 {
		timeout = defaultExec
	}
	timeout = min(timeout, maxExec)
	id := uuid.NewString()
	cctx, cancel := context.WithTimeout(ctx, timeout+execGrace)
	defer cancel()
	params := proto.ExecParams{SessionID: s.id.String(), Cmd: cmd, TimeoutSeconds: int(timeout.Seconds())}
	var res proto.ExecResult
	err := s.execOnce(cctx, id, params, &res)
	if err != nil {
		if _, conn, _ := s.link(); cctx.Err() != nil && conn != nil {
			nctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			_ = conn.Notify(nctx, proto.MethodCancel, proto.CancelParams{ID: id})
			stop()
		}
		return agents.SandboxExecResult{}, fmt.Errorf("running command in sandbox: %w", err)
	}
	return execResult(res), nil
}

// execOnce records the command as the session's one request in flight,
// so that a Kit process that dies while it runs leaves its successor the
// means to fetch the result (Reattach), then runs it.
func (s *session) execOnce(ctx context.Context, id string, params proto.ExecParams, res *proto.ExecResult) error {
	if err := s.usable(); err != nil {
		return err
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("encoding request: %w", err)
	}
	if err := setPending(ctx, s.svc.pool, s.tenantID, s.id, s.svc.owner, id, proto.ReqHash(proto.MethodExec, raw)); err != nil {
		if errors.Is(err, errNotOwner) {
			s.disown()
			return ErrSessionLost
		}
		return err
	}
	err = s.callOnce(ctx, false, proto.MethodExec, json.RawMessage(raw), res, id)
	// The record stays when the outcome is unknown here (this process
	// lost the session, or stopped waiting): whoever owns the session
	// next settles it with the runner (settlePending).
	if ctx.Err() == nil && !errors.Is(err, ErrSessionLost) {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if cerr := clearPending(dctx, s.svc.pool, s.tenantID, s.id, id); cerr != nil {
			slog.Error("sandbox session", "error", cerr)
		}
	}
	return err
}

// handedOn reports whether the session has passed out of this handle's
// hands: let go of, frozen, or taken over by another Kit process. The
// lease is read once more here, because a process that has just lost it
// may not have noticed yet, and its Close must not destroy a sandbox its
// successor is using.
func (s *session) handedOn(ctx context.Context) bool {
	if s.gone() {
		return true
	}
	if s.lost.Load() {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	other, err := ownedByAnother(cctx, s.svc.pool, s.tenantID, s.id, s.svc.owner)
	if err != nil || !other {
		return false
	}
	s.disown()
	return true
}

func execResult(res proto.ExecResult) agents.SandboxExecResult {
	out := agents.SandboxExecResult{
		ExitCode: res.ExitCode, Stdout: clipOutput(res.Stdout), Stderr: clipOutput(res.Stderr), TimedOut: res.TimedOut,
	}
	if res.OverDisk {
		out.Killed = agents.SandboxKilledDisk
	}
	return out
}

// Close destroys the session on the runner and records it closed. Safe to
// call twice, and on a lost session. If the runner is away the row is
// closed all the same, and the runner's copy is destroyed as an orphan
// when it next says hello.
func (s *session) Close(ctx context.Context) error {
	var err error
	s.closeOnce.Do(func() {
		// Detached from ctx: a run that ended by cancellation must still
		// have its sandbox destroyed and its row closed.
		ctx := context.WithoutCancel(ctx)
		if s.handedOn(ctx) {
			// Not this handle's session any more: the sandbox and its
			// row belong to whoever owns it now.
			s.closed.Store(true)
			return
		}
		wasLost := s.lost.Load()
		if _, conn, _ := s.link(); !wasLost && conn != nil {
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err = s.translate(conn.Call(cctx, proto.MethodSessionClose,
				proto.SessionParams{SessionID: s.id.String()}, nil, newReqID()))
			cancel()
			if errors.Is(err, ErrSessionLost) || errors.Is(err, errDropped) {
				err = nil
			}
		}
		s.closed.Store(true)
		s.end()
		s.svc.hub.forgetSession(s)
		dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		status := statusClosed
		if wasLost {
			status = statusLost
		}
		if dbErr := endSession(dctx, s.svc.pool, s.tenantID, s.id, status); dbErr != nil && err == nil {
			err = dbErr
		}
	})
	if err != nil {
		return fmt.Errorf("closing sandbox session: %w", err)
	}
	return nil
}
