package sandbox

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox/proto"
)

// handedOver sets up a session with a command in flight whose last owner
// is gone, held by a fake runner that is connected to a new Kit process.
// raw scripts the fake's answers to replay.
func handedOver(t *testing.T, raw func(req *jsonrpc2.Request, p proto.ReplayParams) (any, *jsonrpc2.Error, bool)) (*kit, *fakeRunner, agents.SandboxOpenRequest, string) {
	t.Helper()
	opts := Options{LeaseTTL: time.Hour, ReattachWait: 5 * time.Second}
	k := newKit(t, opts)
	c := k.tenant()
	f := k.connectFake(c, NewRunner{MaxSessions: 1}, proto.HelloParams{})
	f.raw = func(req *jsonrpc2.Request) (any, *jsonrpc2.Error, bool) {
		if req.Method != proto.MethodReplay {
			return nil, nil, false
		}
		var p proto.ReplayParams
		_ = json.Unmarshal(*req.Params, &p)
		return raw(req, p)
	}
	ctx := context.Background()
	req := agents.SandboxOpenRequest{TenantID: c.TenantID, RunID: uuid.New()}
	first, err := k.svc.Sandbox().Open(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.pool.Exec(ctx, `UPDATE sandbox_sessions SET pending_req_id = 'req-1', pending_req_hash = 'h1'
		WHERE tenant_id = $1 AND id = $2`, c.TenantID, first.ID()); err != nil {
		t.Fatal(err)
	}
	if err := first.(agents.SandboxDetacher).Detach(ctx); err != nil {
		t.Fatal(err)
	}
	k.redeploy(opts, false)
	if err := k.reconnect(f, proto.HelloParams{Sessions: []string{first.ID()}}); err != nil {
		t.Fatal(err)
	}
	k.waitOnline(c, f.id)
	return k, f, req, first.ID()
}

func pendingOf(t *testing.T, k *kit, tenantID uuid.UUID, id string) string {
	t.Helper()
	var p string
	if err := k.pool.QueryRow(context.Background(),
		`SELECT COALESCE(pending_req_id, '') FROM sandbox_sessions WHERE tenant_id = $1 AND id = $2`, tenantID, id).Scan(&p); err != nil {
		t.Fatal(err)
	}
	return p
}

// A replayed outcome that is an error of the command's own is a finished
// outcome: the model is told how it failed, the command is acknowledged
// and the session carries on. It used to fail Reattach and leak the
// session.
func TestReattach_ReplayedCommandErrorIsAnOutcome(t *testing.T) {
	k, _, req, id := handedOver(t, func(_ *jsonrpc2.Request, p proto.ReplayParams) (any, *jsonrpc2.Error, bool) {
		if strings.HasPrefix(p.ID, "probe-") {
			return proto.ReplayResult{ID: p.ID, Hash: p.Hash, State: proto.ReplayUnknown}, nil, true
		}
		return proto.ReplayResult{ID: p.ID, Hash: p.Hash, State: proto.ReplayDone,
			Error: &proto.ReplayError{Code: -32000, Message: "disk exploded"}}, nil, true
	})
	sess, interrupted, err := k.svc.Sandbox().(agents.SandboxResumer).Reattach(context.Background(), req)
	if err != nil || sess == nil {
		t.Fatalf("Reattach = %v, %v; want the session back", sess, err)
	}
	defer sess.Close(context.Background())
	if interrupted == nil || interrupted.Result == nil || !strings.Contains(interrupted.Result.Stderr, "disk exploded") || interrupted.Result.ExitCode == 0 {
		t.Fatalf("interrupted = %+v, want the failure as the command's result", interrupted)
	}
	if p := pendingOf(t, k, req.TenantID, id); p != "" {
		t.Fatalf("pending request %q not cleared", p)
	}
}

// When Reattach fails after taking the session, nothing is left behind:
// the slot is free, the row closed, the lease renewal stopped.
func TestReattach_FailureReleasesTheSession(t *testing.T) {
	var taken *session
	var k *kit
	k, f, req, id := handedOver(t, func(_ *jsonrpc2.Request, p proto.ReplayParams) (any, *jsonrpc2.Error, bool) {
		if strings.HasPrefix(p.ID, "probe-") {
			// The probe fails with an error of the runner's own making.
			k.svc.hub.mu.Lock()
			taken = k.svc.hub.sessions[uuid.MustParse(p.SessionID)]
			k.svc.hub.mu.Unlock()
			return nil, &jsonrpc2.Error{Code: -32000, Message: "runner is confused"}, true
		}
		return proto.ReplayResult{ID: p.ID, Hash: p.Hash, State: proto.ReplayDone,
			Error: &proto.ReplayError{Code: -32000, Message: "boom"}}, nil, true
	})
	sess, _, err := k.svc.Sandbox().(agents.SandboxResumer).Reattach(context.Background(), req)
	if err == nil || sess != nil {
		t.Fatalf("Reattach = %v, %v; want an error", sess, err)
	}
	if taken == nil {
		t.Fatal("the probe never ran")
	}
	select {
	case <-taken.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the failed session still renews its lease and holds its timers")
	}
	if n := k.svc.hub.info(req.TenantID)[f.id].sessions; n != 0 {
		t.Fatalf("hub still counts %d sessions on the runner", n)
	}
	row, _ := getSession(context.Background(), k.pool, req.TenantID, uuid.MustParse(id))
	if row == nil || row.Status == statusOpen {
		t.Fatalf("row = %+v, want it ended", row)
	}
	if p := pendingOf(t, k, req.TenantID, id); p != "" {
		t.Fatalf("pending request %q not cleared", p)
	}
}
