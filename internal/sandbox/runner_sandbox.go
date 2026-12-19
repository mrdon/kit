package sandbox

import (
	"context"
	"encoding/base64"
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
var ErrSessionLost = errors.New("sandbox session lost: its runner disconnected or the session expired")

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
// waits for a runner to appear or free up: with none available it returns
// agents.ErrNoRunner at once, and code is never run anywhere else.
func (rs *runnerSandbox) Open(ctx context.Context, req agents.SandboxOpenRequest) (agents.SandboxSession, error) {
	if req.TenantID == uuid.Nil {
		return nil, errors.New("opening sandbox: tenant is required")
	}
	s := rs.svc
	tried := map[uuid.UUID]bool{}
	var lastErr error
	for {
		lr, conn := s.hub.reserve(req.TenantID, tried)
		if lr == nil {
			if lastErr != nil {
				return nil, fmt.Errorf("opening sandbox: %w", lastErr)
			}
			return nil, agents.ErrNoRunner
		}
		sess, err := s.openOn(ctx, lr, conn, req)
		if err == nil {
			return sess, nil
		}
		tried[lr.id] = true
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
	sess := &session{svc: s, lr: lr, conn: conn, id: uuid.New(), tenantID: req.TenantID}
	row := SessionRow{
		ID: sess.id, TenantID: req.TenantID, RunnerID: lr.id,
		ImageVersion: image, ExpiresAt: time.Now().Add(ttl),
	}
	if req.RunID != uuid.Nil {
		row.RunID = &req.RunID
	}
	if err := insertSession(ctx, s.pool, row); err != nil {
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
	lr       *liveRunner
	conn     *jsonrpc2.Conn
	id       uuid.UUID
	tenantID uuid.UUID

	lost      atomic.Bool
	closeOnce sync.Once
	closed    atomic.Bool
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

// call makes one request to the runner and translates its errors.
func (s *session) call(ctx context.Context, method string, params, result any, opts ...jsonrpc2.CallOption) error {
	if err := s.usable(); err != nil {
		return err
	}
	if len(opts) == 0 {
		opts = []jsonrpc2.CallOption{newReqID()}
	}
	return s.translate(s.conn.Call(ctx, method, params, result, opts...))
}

func (s *session) translate(err error) error {
	var re *jsonrpc2.Error
	switch {
	case err == nil:
		return nil
	case errors.Is(err, jsonrpc2.ErrClosed):
		s.lost.Store(true)
		return ErrSessionLost
	case !errors.As(err, &re):
		return err
	}
	switch re.Code {
	case proto.CodeNoSession:
		s.lost.Store(true)
		return ErrSessionLost
	case proto.CodeNotFound:
		return fmt.Errorf("%s: %w", re.Message, fs.ErrNotExist)
	case proto.CodeBadPath:
		return fmt.Errorf("%s: %w", re.Message, proto.ErrBadPath)
	default:
		return errors.New(re.Message)
	}
}

// Exec runs cmd in the sandbox. If ctx ends first the runner is told to
// kill the command. The command runs in the sandbox or not at all.
func (s *session) Exec(ctx context.Context, cmd string, timeout time.Duration) (agents.SandboxExecResult, error) {
	if timeout <= 0 {
		timeout = defaultExec
	}
	timeout = min(timeout, maxExec)
	id := uuid.NewString()
	cctx, cancel := context.WithTimeout(ctx, timeout+execGrace)
	defer cancel()
	var res proto.ExecResult
	err := s.call(cctx, proto.MethodExec, proto.ExecParams{
		SessionID: s.id.String(), Cmd: cmd, TimeoutSeconds: int(timeout.Seconds()),
	}, &res, jsonrpc2.PickID(jsonrpc2.ID{Str: id, IsString: true}))
	if err != nil {
		if cctx.Err() != nil {
			nctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			_ = s.conn.Notify(nctx, proto.MethodCancel, proto.CancelParams{ID: id})
			stop()
		}
		return agents.SandboxExecResult{}, fmt.Errorf("running command in sandbox: %w", err)
	}
	return agents.SandboxExecResult{
		ExitCode: res.ExitCode, Stdout: res.Stdout, Stderr: res.Stderr, TimedOut: res.TimedOut,
	}, nil
}

func (s *session) ReadFile(ctx context.Context, path string) ([]byte, error) {
	rel, err := proto.CleanRelPath(path)
	if err != nil {
		return nil, fmt.Errorf("reading %q: %w", path, err)
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	var res proto.ReadResult
	if err := s.call(ctx, proto.MethodRead, proto.ReadParams{SessionID: s.id.String(), Path: rel}, &res); err != nil {
		return nil, fmt.Errorf("reading %q: %w", path, err)
	}
	data, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		return nil, fmt.Errorf("reading %q: runner sent bad data: %w", path, err)
	}
	return data, nil
}

func (s *session) WriteFile(ctx context.Context, path string, data []byte) error {
	rel, err := proto.CleanRelPath(path)
	if err != nil {
		return fmt.Errorf("writing %q: %w", path, err)
	}
	if len(data) > proto.MaxFileBytes {
		return fmt.Errorf("writing %q: file is over the 25 MB cap", path)
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	err = s.call(ctx, proto.MethodWrite, proto.WriteParams{
		SessionID: s.id.String(), Path: rel, Data: base64.StdEncoding.EncodeToString(data),
	}, nil)
	if err != nil {
		return fmt.Errorf("writing %q: %w", path, err)
	}
	return nil
}

func (s *session) ChangedFiles(ctx context.Context, dir string) ([]agents.SandboxFile, error) {
	rel, err := proto.CleanRelPath(dir)
	if err != nil {
		return nil, fmt.Errorf("listing %q: %w", dir, err)
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	var res proto.ChangedFilesResult
	err = s.call(ctx, proto.MethodChangedFiles, proto.ChangedFilesParams{SessionID: s.id.String(), Dir: rel}, &res)
	if err != nil {
		return nil, fmt.Errorf("listing %q: %w", dir, err)
	}
	out := make([]agents.SandboxFile, 0, len(res.Files))
	for _, f := range res.Files {
		out = append(out, agents.SandboxFile{Path: f.Path, SHA256: f.SHA256, Size: f.Size, Symlink: f.Symlink})
	}
	return out, nil
}

// Close destroys the session on the runner and records it closed. Safe to
// call twice, and on a lost session.
func (s *session) Close(ctx context.Context) error {
	var err error
	s.closeOnce.Do(func() {
		// Detached from ctx: a run that ended by cancellation must still
		// have its sandbox destroyed and its row closed.
		ctx := context.WithoutCancel(ctx)
		wasLost := s.lost.Load()
		if !wasLost {
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err = s.translate(s.conn.Call(cctx, proto.MethodSessionClose,
				proto.SessionParams{SessionID: s.id.String()}, nil, newReqID()))
			cancel()
			if errors.Is(err, ErrSessionLost) {
				err = nil
			}
		}
		s.closed.Store(true)
		s.svc.hub.forget(s.lr, s.id)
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
