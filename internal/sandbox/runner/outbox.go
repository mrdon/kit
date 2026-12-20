package runner

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// outbox makes the requests that change a session run at most once per
// request id, and keeps each one's result until Kit acknowledges it, so
// a result is not lost with the connection it was to travel on
// (docs/agent-sandbox.md, section 2).
//
// It lives in the runner's memory: it survives any number of dropped
// connections and does not survive the runner process, which takes its
// sessions with it anyway.
type outbox struct {
	mu       sync.Mutex
	sessions map[string]*sessionBox
}

type sessionBox struct {
	entries map[string]*outEntry
	// finished lists finished entries oldest first, for eviction.
	finished []string
	bytes    int
	// gone remembers the hash of results no longer held, so a request
	// that ran is never mistaken for one that did not arrive.
	gone     map[string]string
	goneList []string
}

type outEntry struct {
	hash   string
	done   chan struct{}
	result json.RawMessage
	err    *jsonrpc2.Error
}

// maxGone bounds the ids remembered per session after their results
// were dropped.
const maxGone = 1024

func newOutbox() *outbox { return &outbox{sessions: map[string]*sessionBox{}} }

func (o *outbox) box(session string) *sessionBox {
	b := o.sessions[session]
	if b == nil {
		b = &sessionBox{entries: map[string]*outEntry{}, gone: map[string]string{}}
		o.sessions[session] = b
	}
	return b
}

func mismatch() *jsonrpc2.Error {
	return rpcErr(proto.CodeReplayMismatch, "that request id was used for a different request")
}

func resultGone() *jsonrpc2.Error {
	return rpcErr(proto.CodeReplayMismatch, "that request already ran and its result is no longer held")
}

// do runs fn as request id of a session, unless that id has been seen:
// then it waits for the first run and returns its outcome, or refuses if
// the hash differs. fn runs at most once per (session, id) for the life
// of the session. ctx only bounds how long a duplicate waits.
func (o *outbox) do(ctx context.Context, session, id, hash string, fn func() (any, *jsonrpc2.Error)) (json.RawMessage, *jsonrpc2.Error) {
	o.mu.Lock()
	b := o.box(session)
	if h, was := b.gone[id]; was {
		o.mu.Unlock()
		if h != hash {
			return nil, mismatch()
		}
		return nil, resultGone()
	}
	if e := b.entries[id]; e != nil {
		o.mu.Unlock()
		return e.wait(ctx, hash)
	}
	e := &outEntry{hash: hash, done: make(chan struct{})}
	b.entries[id] = e
	o.mu.Unlock()

	res, rerr := fn()
	if rerr == nil {
		raw, err := json.Marshal(res)
		if err != nil {
			rerr = rpcErr(jsonrpc2.CodeInternalError, "encoding result: "+err.Error())
		}
		e.result = raw
	}
	e.err = rerr
	close(e.done)
	o.finish(session, id, e)
	return e.result, e.err
}

func (e *outEntry) wait(ctx context.Context, hash string) (json.RawMessage, *jsonrpc2.Error) {
	if e.hash != hash {
		return nil, mismatch()
	}
	select {
	case <-e.done:
		return e.result, e.err
	case <-ctx.Done():
		return nil, rpcErr(jsonrpc2.CodeInternalError, "gave up waiting for the request to finish")
	}
}

// finish records a finished entry and keeps the session's outbox inside
// its bounds by dropping the oldest finished results.
func (o *outbox) finish(session, id string, e *outEntry) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b := o.sessions[session]
	if b == nil || b.entries[id] != e {
		return // the session closed meanwhile
	}
	b.finished = append(b.finished, id)
	b.bytes += len(e.result)
	for len(b.finished) > proto.MaxOutboxResults || (b.bytes > proto.MaxOutboxBytes && len(b.finished) > 1) {
		b.forget(b.finished[0])
	}
}

// forget drops a finished result, remembering that the request ran.
func (b *sessionBox) forget(id string) {
	e := b.entries[id]
	if e == nil {
		return
	}
	select {
	case <-e.done:
	default:
		return // still running: never forgotten
	}
	delete(b.entries, id)
	b.bytes -= len(e.result)
	for i, f := range b.finished {
		if f == id {
			b.finished = append(b.finished[:i], b.finished[i+1:]...)
			break
		}
	}
	b.gone[id] = e.hash
	b.goneList = append(b.goneList, id)
	if len(b.goneList) > maxGone {
		delete(b.gone, b.goneList[0])
		b.goneList = b.goneList[1:]
	}
}

// replay answers results.replay.
func (o *outbox) replay(ctx context.Context, p proto.ReplayParams) (*proto.ReplayResult, *jsonrpc2.Error) {
	out := &proto.ReplayResult{ID: p.ID, Hash: p.Hash}
	o.mu.Lock()
	b := o.sessions[p.SessionID]
	var e *outEntry
	if b != nil {
		if h, was := b.gone[p.ID]; was {
			o.mu.Unlock()
			if h != p.Hash {
				return nil, mismatch()
			}
			out.State = proto.ReplayGone
			return out, nil
		}
		e = b.entries[p.ID]
	}
	o.mu.Unlock()
	if e == nil {
		out.State = proto.ReplayUnknown
		return out, nil
	}
	res, rerr := e.wait(ctx, p.Hash)
	if rerr != nil && e.hash != p.Hash {
		return nil, rerr
	}
	select {
	case <-e.done:
	default:
		return nil, rerr // the wait was cut short; Kit asks again
	}
	out.State, out.Result = proto.ReplayDone, res
	if rerr != nil {
		out.Error = &proto.ReplayError{Code: rerr.Code, Message: rerr.Message}
	}
	return out, nil
}

// ack drops results Kit says it holds.
func (o *outbox) ack(p proto.AckParams) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b := o.sessions[p.SessionID]
	if b == nil {
		return
	}
	for i, id := range p.IDs {
		if i >= 4*proto.MaxOutboxResults {
			break
		}
		b.forget(id)
	}
}

// drop forgets a closed session's outbox.
func (o *outbox) drop(session string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.sessions, session)
}

// held is how many results are kept for a session (tests).
func (o *outbox) held(session string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	if b := o.sessions[session]; b != nil {
		return len(b.entries)
	}
	return 0
}
