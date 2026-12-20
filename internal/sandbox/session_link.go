package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// A session outlives the connection it was opened on
// (docs/agent-sandbox.md, section 2). When the runner's socket drops,
// the session is held: calls on it wait for the runner to come back and
// say, in a hello that proves its key, that it still has the session.
// Then the session is bound to the new connection and the calls go on.
// If the runner stays away for the grace period the session is lost.

// errDropped is one attempt failing because the connection went away.
var errDropped = errors.New("the connection to the runner dropped")

// errNotOwner means another Kit process holds the session's lease.
var errNotOwner = errors.New("this Kit process no longer owns the sandbox session")

// commandError is the error a replayed request itself ended with: a
// finished outcome, as opposed to a failure to learn the outcome.
type commandError struct{ error }

func (e *commandError) Unwrap() error { return e.error }

// errResultLost is returned for a request that ran on the runner whose
// result can no longer be had. It is never sent again.
var errResultLost = errors.New("the command ran, but the connection dropped and its result was lost")

// link returns the session's current connection, nil while its runner is
// away, and a channel closed the next time that changes.
func (s *session) link() (*liveRunner, *jsonrpc2.Conn, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lr, s.conn, s.changed
}

// attach binds the session to a runner connection and wakes its waiters.
func (s *session) attach(lr *liveRunner, conn *jsonrpc2.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lr, s.conn = lr, conn
	s.wakeLocked()
}

// unlink records that conn is gone, if it is still the session's.
func (s *session) unlink(conn *jsonrpc2.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == conn {
		s.conn = nil
		s.wakeLocked()
	}
}

// away records that the runner's connection conn dropped at since. It
// reports whether the session was on that connection.
func (s *session) away(conn *jsonrpc2.Conn, since time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil && s.conn != conn {
		return false
	}
	s.conn, s.awaySince = nil, since
	s.wakeLocked()
	return true
}

// stillAway reports whether the session has had no connection since the
// disconnect at since.
func (s *session) stillAway(since time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn == nil && s.awaySince.Equal(since)
}

func (s *session) wakeLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// waitLink returns a connection to call on, waiting through a disconnect
// until the runner is back, the session is lost, or ctx ends.
func (s *session) waitLink(ctx context.Context) (*liveRunner, *jsonrpc2.Conn, error) {
	for {
		if err := s.usable(); err != nil {
			return nil, nil, err
		}
		lr, conn, changed := s.link()
		if conn != nil {
			return lr, conn, nil
		}
		select {
		case <-changed:
		case <-s.svc.released:
			if s.frozen.Load() {
				return nil, nil, ErrSessionLost
			}
			select {
			case <-changed:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

// freeze stops the session the way its process dying would (Halt): no
// more renewals, no timers, no connection, and nothing written anywhere.
// What is on the runner and in the database is left exactly as it is.
func (s *session) freeze() {
	s.frozen.Store(true)
	s.end()
	s.mu.Lock()
	s.conn = nil
	s.mu.Unlock()
	s.svc.hub.forgetSession(s)
}

// gone reports whether this handle no longer stands for the session: it
// was frozen, or the session was taken over by another owner. Such a
// handle must change nothing on the runner or in the database.
func (s *session) gone() bool { return s.frozen.Load() || s.disowned.Load() }

// attempt makes one call on one connection.
func (s *session) attempt(ctx context.Context, lr *liveRunner, conn *jsonrpc2.Conn, big bool, method string, params, result any, id string) error {
	if big {
		lr.bigReplies.Add(1)
		defer lr.bigReplies.Add(-1)
	}
	err := conn.Call(ctx, method, params, result, jsonrpc2.PickID(jsonrpc2.ID{Str: id, IsString: true}))
	if errors.Is(err, jsonrpc2.ErrClosed) {
		s.unlink(conn)
		return errDropped
	}
	return s.translate(err)
}

// call makes a request that is safe to repeat (a read): after a dropped
// connection it is simply sent again.
func (s *session) call(ctx context.Context, big bool, method string, params, result any) error {
	for {
		lr, conn, err := s.waitLink(ctx)
		if err != nil {
			return err
		}
		if err = s.attempt(ctx, lr, conn, big, method, params, result, uuid.NewString()); !errors.Is(err, errDropped) {
			return err
		}
	}
}

// callOnce makes a request that must run at most once (exec, write,
// changed_files). The runner keys it on id and on a hash of the exact
// bytes sent. If the connection drops, Kit waits for the runner, asks for
// that request's outcome, and sends the request again only when the
// runner says it never arrived. The result is acknowledged so the runner
// can drop it.
func (s *session) callOnce(ctx context.Context, big bool, method string, params, result any, id string) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("encoding request: %w", err)
	}
	hash := proto.ReqHash(method, raw)
	replay := false
	for {
		lr, conn, err := s.waitLink(ctx)
		if err != nil {
			return err
		}
		if replay {
			var again bool
			again, err = s.replay(ctx, lr, conn, big, id, hash, result)
			if again {
				replay = false
				continue
			}
		} else {
			err = s.attempt(ctx, lr, conn, big, method, json.RawMessage(raw), result, id)
		}
		if errors.Is(err, errDropped) {
			replay = true
			continue
		}
		if ctx.Err() == nil {
			s.ack(conn, id)
		}
		return err
	}
}

// replay asks the runner for the outcome of request id. resend is true
// when the runner never received it.
func (s *session) replay(ctx context.Context, lr *liveRunner, conn *jsonrpc2.Conn, big bool, id, hash string, result any) (resend bool, err error) {
	var rr proto.ReplayResult
	err = s.attempt(ctx, lr, conn, big, proto.MethodReplay,
		proto.ReplayParams{SessionID: s.id.String(), ID: id, Hash: hash}, &rr, uuid.NewString())
	if err != nil {
		return false, err
	}
	// The answer must be about the request that was asked for. A runner
	// that answers with another request's outcome is not believed.
	if rr.ID != id || rr.Hash != hash {
		s.markLost()
		return false, fmt.Errorf("%w: a replayed result did not match its request: %w", ErrSessionLost, errBadAnswer)
	}
	switch rr.State {
	case proto.ReplayUnknown:
		return true, nil
	case proto.ReplayGone:
		return false, errResultLost
	case proto.ReplayDone:
		if rr.Error != nil {
			err := s.translate(&jsonrpc2.Error{Code: rr.Error.Code, Message: rr.Error.Message})
			if errors.Is(err, ErrSessionLost) {
				return false, err
			}
			return false, &commandError{err}
		}
		if result == nil || len(rr.Result) == 0 {
			return false, nil
		}
		if err := json.Unmarshal(rr.Result, result); err != nil {
			return false, fmt.Errorf("decoding a replayed result: %w", errBadAnswer)
		}
		return false, nil
	}
	return false, fmt.Errorf("unknown replay state: %w", errBadAnswer)
}

// ack tells the runner Kit holds the result of a request. Best effort:
// an unacknowledged result is pushed out of the outbox by later ones.
func (s *session) ack(conn *jsonrpc2.Conn, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = conn.Notify(ctx, proto.MethodAck, proto.AckParams{SessionID: s.id.String(), IDs: []string{id}})
}

// keepLease renews the session's owner lease until the session ends. If
// the lease turns out to be someone else's, this process stops using the
// session at once: it is lost here, and left alone on the runner and in
// the database, which are the new owner's.
func (s *session) keepLease() {
	every := s.svc.opts.LeaseTTL / 3
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-s.done:
				return
			case <-t.C:
			}
			ctx, cancel := context.WithTimeout(context.Background(), every)
			mine, err := renewLease(ctx, s.svc.pool, s.tenantID, s.id, s.svc.owner, s.svc.opts.LeaseTTL)
			cancel()
			if err != nil {
				slog.Warn("renewing sandbox session lease", "session", s.id, "error", err)
				continue
			}
			if !mine && !s.closed.Load() && !s.lost.Load() {
				slog.Warn("sandbox session is no longer this process's", "session", s.id, "tenant_id", s.tenantID)
				s.disown()
				return
			}
		}
	}()
}

// disown drops the session from this process without touching the
// runner's copy or the database row.
func (s *session) disown() {
	s.disowned.Store(true)
	if s.lost.Swap(true) {
		return
	}
	s.end()
	s.svc.hub.forgetSession(s)
}

// end stops the session's timers and wakes anything waiting on it.
func (s *session) end() {
	s.endOnce.Do(func() {
		close(s.done)
		s.mu.Lock()
		if s.expiry != nil {
			s.expiry.Stop()
		}
		s.wakeLocked()
		s.mu.Unlock()
	})
}

// expireIn starts Kit's own clock on the session. The runner drops it at
// its TTL too, but Kit does not learn of that, and a caller that died
// never calls Close: without this the slot would be held for good.
func (s *session) expireIn(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expiry = time.AfterFunc(d, s.expire)
}
