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
		return r.handleExec(conn, req)
	case proto.MethodCancel:
		if p, e := decode[proto.CancelParams](req); e == nil {
			r.cancel(p.ID)
		}
		return nil, nil //nolint:nilnil // a notification has no reply
	default:
		return r.handleFile(req)
	}
}

func (r *Runner) handleFile(req *jsonrpc2.Request) (any, error) {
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
		return struct{}{}, asErr(writeFile(s.dir, p.Path, p.Data))
	case proto.MethodChangedFiles:
		p, e := decode[proto.ChangedFilesParams](req)
		if e != nil {
			return nil, e
		}
		s, e := r.mgr.get(p.SessionID)
		if e != nil {
			return nil, e
		}
		res, e := changedFiles(s.dir, p.Dir)
		return res, asErr(e)
	default:
		return nil, rpcErr(jsonrpc2.CodeMethodNotFound, "unknown method "+req.Method)
	}
}

// handleExec runs a command. The command's lifetime is tied to the
// session and to a cancel from Kit, not to this connection: if the socket
// drops mid-command it runs on to completion (R3 delivers the result from
// an outbox; today it is lost).
func (r *Runner) handleExec(conn *jsonrpc2.Conn, req *jsonrpc2.Request) (any, error) {
	p, e := decode[proto.ExecParams](req)
	if e != nil {
		return nil, e
	}
	s, e := r.mgr.get(p.SessionID)
	if e != nil {
		return nil, e
	}
	id := reqID(req.ID)
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.cancels[id] = cancel
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.cancels, id)
		r.mu.Unlock()
		cancel()
	}()

	out := func(stream, data string) {
		nctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = conn.Notify(nctx, proto.MethodExecOutput, proto.ExecOutputParams{ID: id, Stream: stream, Data: data})
	}
	res, e := r.mgr.exec(ctx, s, p.Cmd, clampTimeout(p.TimeoutSeconds), out)
	if e != nil {
		return nil, e
	}
	return res, nil
}

func (r *Runner) cancel(id string) {
	r.mu.Lock()
	cancel := r.cancels[id]
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}
