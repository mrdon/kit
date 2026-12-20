package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox/proto"
)

// Re-attaching sessions (docs/agent-sandbox.md, section 2).
//
// A runner's hello lists the sessions it holds. The list is a claim by
// the tenant's machine, so it is only ever read against Kit's own
// records: a session counts only if Kit's database has it open for this
// runner's tenant and this runner's own row. The connection's identity
// (runner id, tenant) comes from the verified token and hello proof,
// never from anything in the list.

// reconcile squares what a runner says it holds with Kit's records,
// before the connection becomes the runner's. It returns the sessions
// the runner is to destroy.
//
//   - A session this process drives that the runner no longer lists is
//     lost (the runner restarted, or dropped it).
//   - A session Kit has open on this runner that no run here drives is
//     parked for a resuming run to take, for the owner grace period.
//   - Anything else the runner lists is unknown to Kit for this runner:
//     another tenant's id, a closed session, a made-up one. It is never
//     attached to anything; the runner is told to destroy it.
func (s *Service) reconcile(ctx context.Context, lr *liveRunner, listed []string) (orphans []string, err error) {
	rows, err := openSessionsOn(ctx, s.pool, lr.tenantID, lr.id)
	if err != nil {
		return nil, err
	}
	held := map[uuid.UUID]*session{}
	for _, sess := range s.hub.sessionsOf(lr.id) {
		held[sess.id] = sess
	}
	has := map[uuid.UUID]bool{}
	keep := make([]uuid.UUID, 0, len(listed))
	for _, raw := range listed {
		id, perr := uuid.Parse(raw)
		row := rows[id]
		if perr != nil || row == nil {
			orphans = append(orphans, raw)
			continue
		}
		has[id] = true
		keep = append(keep, id)
		if held[id] == nil {
			s.hub.park(&parkedSession{id: id, tenantID: lr.tenantID, runnerID: lr.id}, s.opts.OwnerGrace, s.parkedTimeout)
		}
	}
	for id, sess := range held {
		if !has[id] {
			slog.Warn("sandbox session lost: its runner no longer has it", "session", id, "tenant_id", lr.tenantID)
			sess.markLost()
		}
	}
	s.hub.unparkExcept(lr.id, has)
	if err := loseSessionsExcept(ctx, s.pool, lr.tenantID, lr.id, keep); err != nil {
		return nil, err
	}
	return orphans, nil
}

// parkedTimeout ends a session nobody came back for: it is destroyed on
// the runner and recorded lost. A session another Kit process holds a
// live lease on is left parked for another period.
func (s *Service) parkedTimeout(p *parkedSession) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := openSessionsOn(ctx, s.pool, p.tenantID, p.runnerID)
	if err == nil && rows[p.id] != nil && rows[p.id].OwnerLive && rows[p.id].OwnerID != s.owner {
		if s.hub.unpark(p) {
			s.hub.park(p, s.opts.OwnerGrace, s.parkedTimeout)
		}
		return
	}
	if !s.hub.unpark(p) {
		return
	}
	slog.Info("destroying a sandbox session no run came back for", "session", p.id, "tenant_id", p.tenantID)
	if err := endSession(ctx, s.pool, p.tenantID, p.id, statusLost); err != nil {
		slog.Error("sandbox session", "error", err)
	}
	if lr := s.hub.get(p.runnerID); lr != nil && s.hub.isReady(lr) {
		_ = lr.conn.Call(ctx, proto.MethodSessionClose, proto.SessionParams{SessionID: p.id.String()}, nil, newReqID())
	}
}

// Reattach gives a resuming run the sandbox session it had: the open
// session recorded for that run of that tenant, if its runner still
// holds it. It implements agents.SandboxResumer.
//
// It returns no session and no error when there is nothing to come back to (no
// open session, or the runner lost it or did not return in time): the
// caller opens a fresh one. ErrSandboxOwned means another Kit process
// holds a live lease on the session, and nothing was touched.
//
// If a command was in flight when the last owner went away, its outcome
// is returned once and the command is never run again.
func (rs *runnerSandbox) Reattach(ctx context.Context, req agents.SandboxOpenRequest) (agents.SandboxSession, *agents.SandboxInterrupted, error) {
	s := rs.svc
	if req.RunID == uuid.Nil || s.draining.Load() {
		return nil, nil, nil
	}
	row, err := openSessionForRun(ctx, s.pool, req.TenantID, req.RunID)
	if err != nil || row == nil {
		return nil, nil, err
	}
	mine, err := claimLease(ctx, s.pool, req.TenantID, row.ID, s.owner, s.opts.LeaseTTL)
	if err != nil {
		return nil, nil, err
	}
	if !mine {
		return nil, nil, agents.ErrSandboxOwned
	}
	sess := s.takeWithin(ctx, row)
	if sess == nil {
		slog.Info("a resuming run's sandbox is gone", "session", row.ID, "tenant_id", req.TenantID)
		if err := endSession(ctx, s.pool, req.TenantID, row.ID, statusLost); err != nil {
			return nil, nil, err
		}
		return nil, nil, nil
	}
	interrupted, err := sess.settlePending(ctx, row)
	if err == nil {
		err = sess.probe(ctx)
	}
	if err != nil {
		// The session is registered, renewing its lease and holding a
		// slot: whichever way this failed, let go of all of it.
		_ = sess.Close(ctx)
		if errors.Is(err, ErrSessionLost) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("re-attaching sandbox: %w", err)
	}
	return sess, interrupted, nil
}

// takeWithin waits, up to ReattachWait, for the session's runner to be
// connected to this process and to have listed the session, and takes it.
func (s *Service) takeWithin(ctx context.Context, row *openRow) *session {
	deadline := time.Now().Add(s.opts.ReattachWait)
	for {
		taken, old := s.hub.take(row.TenantID, row.RunnerID, row.ID, func(lr *liveRunner, conn *jsonrpc2.Conn) *session {
			return s.newSession(row.ID, row.TenantID, lr, conn)
		})
		if old != nil {
			old.disownQuietly()
		}
		if taken != nil {
			taken.expireIn(time.Until(row.ExpiresAt))
			taken.keepLease()
			return taken
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil
		}
		time.Sleep(min(250*time.Millisecond, s.opts.ReattachWait/10+time.Millisecond))
	}
}

// settlePending fetches the outcome of the command that was in flight
// when the session's last owner went away. The id and hash come from
// Kit's own row, written before the command was sent; the runner's
// answer must echo both. Whatever the outcome, the command is finished
// with: it is acknowledged and never sent again.
func (s *session) settlePending(ctx context.Context, row *openRow) (*agents.SandboxInterrupted, error) {
	if row.PendingID == "" {
		return nil, nil //nolint:nilnil // nothing was in flight
	}
	ctx, cancel := context.WithTimeout(ctx, maxExec+execGrace)
	defer cancel()
	out := &agents.SandboxInterrupted{}
	var res proto.ExecResult
	replay := func() (bool, error) {
		lr, conn, err := s.waitLink(ctx)
		if err != nil {
			return false, err
		}
		return s.replay(ctx, lr, conn, false, row.PendingID, row.PendingHash, &res)
	}
	resend, err := replay()
	for errors.Is(err, errDropped) {
		resend, err = replay()
	}
	var ce *commandError
	switch {
	case err == nil && resend:
		out.NotRun = true
	case err == nil:
		r := execResult(res)
		out.Result = &r
	case errors.Is(err, errResultLost):
		out.ResultLost = true
	case errors.As(err, &ce):
		// The command ended in an error of its own: that is its outcome.
		out.Result = &agents.SandboxExecResult{ExitCode: -1, Stderr: "the command failed: " + ce.Error()}
	default:
		return nil, err
	}
	if _, conn, _ := s.link(); conn != nil {
		s.ack(conn, row.PendingID)
	}
	if err := clearPending(ctx, s.svc.pool, s.tenantID, s.id, row.PendingID); err != nil {
		return nil, err
	}
	return out, nil
}

// probe asks the runner about a request that was never sent. A runner
// that still has the session says it does not know the request; one that
// lost the session since its hello says the session is gone.
func (s *session) probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	id := "probe-" + uuid.NewString()
	for {
		lr, conn, err := s.waitLink(ctx)
		if err != nil {
			return err
		}
		_, err = s.replay(ctx, lr, conn, false, id, proto.ReqHash("probe", nil), nil)
		if !errors.Is(err, errDropped) {
			return err
		}
	}
}

// Detach lets go of the session without destroying it: the sandbox stays
// on the runner, and the owner lease is released so that the run's next
// owner can take it at once. It implements agents.SandboxDetacher. The
// session is unusable from here afterwards.
func (s *session) Detach(ctx context.Context) error {
	if s.closed.Load() || s.gone() || s.lost.Swap(true) {
		return nil
	}
	s.disowned.Store(true)
	s.end()
	s.svc.hub.forgetSession(s)
	s.svc.hub.park(&parkedSession{id: s.id, tenantID: s.tenantID, runnerID: s.runnerID}, s.svc.opts.OwnerGrace, s.svc.parkedTimeout)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := releaseLease(ctx, s.svc.pool, s.tenantID, s.id, s.svc.owner); err != nil {
		return err
	}
	return nil
}

// disownQuietly cuts a holder off from a session that a new owner in
// this process took over.
func (s *session) disownQuietly() {
	s.disowned.Store(true)
	if !s.lost.Swap(true) {
		s.end()
	}
}
