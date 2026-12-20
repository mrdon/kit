package runner

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"time"

	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

func hostname() (string, error) { return os.Hostname() }

// reqID is the request id as the string Kit chose. It is what cancel
// names today and what the R3 outbox will key results on.
func reqID(id jsonrpc2.ID) string {
	if id.IsString {
		return id.Str
	}
	return strconv.FormatUint(id.Num, 10)
}

func decode[T any](req *jsonrpc2.Request) (T, *jsonrpc2.Error) {
	var v T
	if req.Params == nil {
		return v, rpcErr(jsonrpc2.CodeInvalidParams, "missing params")
	}
	if err := json.Unmarshal(*req.Params, &v); err != nil {
		return v, rpcErr(jsonrpc2.CodeInvalidParams, "bad params: "+err.Error())
	}
	return v, nil
}

// asErr keeps a nil *jsonrpc2.Error from becoming a non-nil error.
func asErr(e *jsonrpc2.Error) error {
	if e == nil {
		return nil
	}
	return e
}

// handle answers one call from Kit. It runs in its own goroutine per
// request, so a long exec does not block a cancel or a ping.
func (r *Runner) handle(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) (any, error) {
	switch req.Method {
	case proto.MethodPing:
		return struct{}{}, nil
	case proto.MethodSessionOpen:
		p, e := decode[proto.SessionOpenParams](req)
		if e != nil {
			return nil, e
		}
		res, e := r.mgr.open(ctx, p)
		return res, asErr(e)
	case proto.MethodSessionClose:
		p, e := decode[proto.SessionParams](req)
		if e != nil {
			return nil, e
		}
		r.mgr.close(p.SessionID)
		return struct{}{}, nil
	case proto.MethodExec:
		return r.handleExec(ctx, conn, req)
	case proto.MethodReplay:
		p, e := decode[proto.ReplayParams](req)
		if e != nil {
			return nil, e
		}
		// A session the runner no longer has is said to be gone, not
		// "request unknown": Kit must not send the request again.
		if _, e := r.mgr.get(p.SessionID); e != nil {
			return nil, e
		}
		res, e := r.out.replay(ctx, p)
		return res, asErr(e)
	case proto.MethodAck:
		if p, e := decode[proto.AckParams](req); e == nil {
			r.out.ack(p)
		}
		return nil, nil //nolint:nilnil // a notification has no reply
	case proto.MethodCancel:
		if p, e := decode[proto.CancelParams](req); e == nil {
			r.cancel(p.ID)
		}
		return nil, nil //nolint:nilnil // a notification has no reply
	default:
		return r.handleFile(ctx, req)
	}
}

// once runs fn as this request at most once for the life of the session,
// whatever happens to the connection, and answers a repeat of the same
// request with the first run's outcome (outbox.go).
func (r *Runner) once(ctx context.Context, session string, req *jsonrpc2.Request, fn func() (any, *jsonrpc2.Error)) (any, error) {
	raw, e := r.out.do(ctx, session, reqID(req.ID), proto.ReqHash(req.Method, *req.Params), fn)
	if e != nil {
		return nil, e
	}
	return raw, nil
}

func (r *Runner) handleFile(ctx context.Context, req *jsonrpc2.Request) (any, error) {
	switch req.Method {
	case proto.MethodRead:
		p, e := decode[proto.ReadParams](req)
		if e != nil {
			return nil, e
		}
		s, e := r.mgr.get(p.SessionID)
		if e != nil {
			return nil, e
		}
		res, e := readFile(s.dir, p.Path)
		return res, asErr(e)
	case proto.MethodWrite:
		p, e := decode[proto.WriteParams](req)
		if e != nil {
			return nil, e
		}
		s, e := r.mgr.get(p.SessionID)
		if e != nil {
			return nil, e
		}
		return r.once(ctx, s.id, req, func() (any, *jsonrpc2.Error) {
			// Base64 is 4 bytes for 3; close enough for a budget.
			if !r.mgr.roomFor(s, len(p.Data)/4*3) {
				return nil, rpcErr(proto.CodeTooLarge, "that file does not fit in the workspace's disk budget")
			}
			return struct{}{}, writeFile(s.dir, p.Path, p.Data)
		})
	case proto.MethodChangedFiles:
		p, e := decode[proto.ChangedFilesParams](req)
		if e != nil {
			return nil, e
		}
		s, e := r.mgr.get(p.SessionID)
		if e != nil {
			return nil, e
		}
		return r.once(ctx, s.id, req, func() (any, *jsonrpc2.Error) {
			// Stops on a cancel from Kit and when the session closes.
			lctx, done := r.track(reqID(req.ID))
			defer done()
			defer context.AfterFunc(s.ctx, done)()
			return changedFiles(lctx, s.dir, p.Dir, &s.hashes)
		})
	default:
		return nil, rpcErr(jsonrpc2.CodeMethodNotFound, "unknown method "+req.Method)
	}
}

// handleExec runs a command. The command's lifetime is tied to the
// session and to a cancel from Kit, not to this connection: if the socket
// drops mid-command it runs on to completion, and its result waits in
// the outbox for Kit to ask for it (results.replay). ctx, the
// connection's, only bounds how long a repeat of the request waits.
func (r *Runner) handleExec(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) (any, error) {
	p, e := decode[proto.ExecParams](req)
	if e != nil {
		return nil, e
	}
	s, e := r.mgr.get(p.SessionID)
	if e != nil {
		return nil, e
	}
	id := reqID(req.ID)
	return r.once(ctx, s.id, req, func() (any, *jsonrpc2.Error) {
		rctx, done := r.track(id)
		defer done()
		out := func(stream, data string) {
			nctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			_ = conn.Notify(nctx, proto.MethodExecOutput, proto.ExecOutputParams{ID: id, Stream: stream, Data: data})
		}
		res, e := r.mgr.exec(rctx, s, p.Cmd, clampTimeout(p.TimeoutSeconds), out)
		if e != nil {
			return nil, e
		}
		return res, nil
	})
}

// track registers a running request so a cancel from Kit can stop it. The
// returned func ends the request's context and forgets it; it is safe to
// call more than once.
func (r *Runner) track(id string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.cancels[id] = cancel
	r.mu.Unlock()
	return ctx, func() {
		cancel()
		r.mu.Lock()
		delete(r.cancels, id)
		r.mu.Unlock()
	}
}

func (r *Runner) cancel(id string) {
	r.mu.Lock()
	cancel := r.cancels[id]
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}
