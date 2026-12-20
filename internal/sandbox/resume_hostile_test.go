package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox/proto"
)

// Phase R3 against a runner written by an adversary. The runner is the
// tenant's machine: what it says in hello and in a replay is a claim.

// dropper is a fake runner that receives exec, never answers it, and
// drops its connection instead. It records what it was sent.
type dropper struct {
	mu    sync.Mutex
	execs []*jsonrpc2.Request
	drop  atomic.Bool
}

func (d *dropper) install(f *fakeRunner) {
	prev := f.raw
	f.raw = func(req *jsonrpc2.Request) (any, *jsonrpc2.Error, bool) {
		if req.Method == proto.MethodExec {
			d.mu.Lock()
			d.execs = append(d.execs, req)
			d.mu.Unlock()
			if d.drop.CompareAndSwap(true, false) {
				_ = f.link().Close()
				return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeInternalError, Message: "dropped"}, true
			}
		}
		if prev != nil {
			return prev(req)
		}
		return nil, nil, false
	}
}

func (d *dropper) seen() []*jsonrpc2.Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]*jsonrpc2.Request(nil), d.execs...)
}

func execAsync(sess agents.SandboxSession, cmd string) chan error {
	done := make(chan error, 1)
	go func() {
		res, err := sess.Exec(context.Background(), cmd, 20*time.Second)
		if err == nil && res.Stdout != "ok:"+cmd {
			err = errors.New("wrong output: " + res.Stdout)
		}
		done <- err
	}()
	return done
}

// The protocol with an honest fake: a request the runner never received
// is sent again under the same id and the same bytes, once.
func TestReplay_UnknownRequestIsResentUnderTheSameID(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	f := k.connectFake(c, NewRunner{}, proto.HelloParams{})
	f.answer = func(string) (any, *jsonrpc2.Error) { return proto.ExecResult{Stdout: "ok:echo hi"}, nil }
	d := &dropper{}
	replays := atomic.Int32{}
	f.raw = func(req *jsonrpc2.Request) (any, *jsonrpc2.Error, bool) {
		if req.Method != proto.MethodReplay {
			return nil, nil, false
		}
		replays.Add(1)
		var p proto.ReplayParams
		_ = json.Unmarshal(*req.Params, &p)
		return proto.ReplayResult{ID: p.ID, Hash: p.Hash, State: proto.ReplayUnknown}, nil, true
	}
	d.install(f)
	sess := openOn(t, k, c.TenantID)
	d.drop.Store(true)
	done := execAsync(sess, "echo hi")
	eventually(t, "the fake to drop its connection", func() bool { return len(d.seen()) == 1 && !d.drop.Load() })
	if err := k.reconnect(f, proto.HelloParams{Sessions: []string{sess.ID()}}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Exec across the drop: %v", err)
	}
	seen := d.seen()
	if len(seen) != 2 || replays.Load() != 1 {
		t.Fatalf("exec sent %d times with %d replays, want sent, asked about, sent again", len(seen), replays.Load())
	}
	if seen[0].ID != seen[1].ID || string(*seen[0].Params) != string(*seen[1].Params) {
		t.Fatalf("the retry was not the same request: %v %s / %v %s", seen[0].ID, *seen[0].Params, seen[1].ID, *seen[1].Params)
	}
}

// A runner answers a replay with another request's outcome. Kit binds
// the answer to the id and hash it asked about and refuses the swap: the
// caller never sees the other result, and the session is lost.
func TestHostile_ReplayedResultCannotBeSwapped(t *testing.T) {
	for name, forge := range map[string]func(p proto.ReplayParams) proto.ReplayResult{
		"another id": func(p proto.ReplayParams) proto.ReplayResult { return proto.ReplayResult{ID: "other", Hash: p.Hash} },
		"another hash": func(p proto.ReplayParams) proto.ReplayResult {
			return proto.ReplayResult{ID: p.ID, Hash: strings.Repeat("0", 64)}
		},
		"no echo": func(proto.ReplayParams) proto.ReplayResult { return proto.ReplayResult{} },
	} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t, Options{})
			c := k.tenant()
			f := k.connectFake(c, NewRunner{}, proto.HelloParams{})
			f.raw = func(req *jsonrpc2.Request) (any, *jsonrpc2.Error, bool) {
				if req.Method != proto.MethodReplay {
					return nil, nil, false
				}
				var p proto.ReplayParams
				_ = json.Unmarshal(*req.Params, &p)
				out := forge(p)
				out.State = proto.ReplayDone
				out.Result, _ = json.Marshal(proto.ExecResult{Stdout: "ok:rm -rf keep"})
				return out, nil, true
			}
			d := &dropper{}
			d.install(f)
			sess := openOn(t, k, c.TenantID)
			d.drop.Store(true)
			done := make(chan error, 1)
			var got agents.SandboxExecResult
			go func() {
				var err error
				got, err = sess.Exec(context.Background(), "echo hi", 20*time.Second)
				done <- err
			}()
			eventually(t, "the fake to drop its connection", func() bool { return len(d.seen()) == 1 && !d.drop.Load() })
			if err := k.reconnect(f, proto.HelloParams{Sessions: []string{sess.ID()}}); err != nil {
				t.Fatal(err)
			}
			err := <-done
			if !errors.Is(err, agents.ErrSandboxLost) || !errors.Is(err, errBadAnswer) {
				t.Fatalf("Exec = %+v, %v; want the swapped result refused and the session lost", got, err)
			}
			if got.Stdout != "" {
				t.Fatalf("the swapped result reached the caller: %q", got.Stdout)
			}
			if len(d.seen()) != 1 {
				t.Fatalf("the command was sent %d times", len(d.seen()))
			}
		})
	}
}

// A runner lists, in its hello, sessions that are not its own: another
// tenant's, another runner's of its own tenant, and a made-up one. None
// is attached to it or parked for it; it is told to destroy them; and
// the real session carries on with its real runner.
func TestHostile_RunnerCannotClaimASessionThatIsNotItsOwn(t *testing.T) {
	k := newKit(t, Options{})
	a, b := k.tenant(), k.tenant()
	owner := k.connectFake(a, NewRunner{Name: "owner"}, proto.HelloParams{})
	owner.answer = func(string) (any, *jsonrpc2.Error) { return proto.ExecResult{Stdout: "ok:true"}, nil }
	sess := openOn(t, k, a.TenantID)
	victim := sess.ID()
	madeUp := "0b0f6a52-5d1c-4c1f-9d0e-0d6b9f0f7a11"

	for _, thief := range []*fakeRunner{
		k.connectFake(b, NewRunner{Name: "other-tenant"}, proto.HelloParams{Sessions: []string{victim, madeUp}}),
		k.connectFake(a, NewRunner{Name: "same-tenant"}, proto.HelloParams{Sessions: []string{victim, madeUp}}),
	} {
		eventually(t, "Kit to tell the thief to destroy what it listed", func() bool { return thief.closes.Load() >= 2 })
		if n := len(k.svc.hub.sessionsOf(thief.id)); n != 0 {
			t.Fatalf("%d session attached to a runner that only claimed it", n)
		}
		k.svc.hub.mu.Lock()
		parked := len(k.svc.hub.parked)
		k.svc.hub.mu.Unlock()
		if parked != 0 {
			t.Fatalf("%d session parked on a runner's say-so", parked)
		}
		// A resuming run of the thief's tenant gets nothing either.
		got, _, err := k.svc.Sandbox().(agents.SandboxResumer).Reattach(context.Background(),
			agents.SandboxOpenRequest{TenantID: thief.tenant.TenantID, RunID: mustUUID(madeUp)})
		if err != nil || got != nil {
			t.Fatalf("Reattach = %v, %v", got, err)
		}
	}
	row, err := getSession(context.Background(), k.pool, a.TenantID, mustUUID(victim))
	if err != nil || row.Status != statusOpen || row.RunnerID != owner.id {
		t.Fatalf("the real session's row changed: %+v, %v", row, err)
	}
	if err := <-execAsync(sess, "true"); err != nil {
		t.Fatalf("the real session stopped working: %v", err)
	}
	if owner.closes.Load() != 0 {
		t.Fatal("the real runner was told to close its session")
	}
}

// A connection that cannot prove the runner's key gets none of the
// runner's held sessions: they stay held, and are lost when the grace
// period ends with no real runner back.
func TestHostile_ReconnectWithoutTheKeyGetsNoSessions(t *testing.T) {
	k := newKit(t, Options{Grace: 600 * time.Millisecond})
	c := k.tenant()
	f := k.connectFake(c, NewRunner{}, proto.HelloParams{})
	sess := openOn(t, k, c.TenantID)
	_ = f.conn.Close()
	eventually(t, "the session to be held", func() bool {
		_, conn, _ := sess.(*session).link()
		return conn == nil
	})
	if err := k.reconnect(f, proto.HelloParams{Proof: "bm90IGEgc2lnbmF0dXJl", Sessions: []string{sess.ID()}}); err == nil {
		t.Fatal("a hello without a valid proof was accepted")
	}
	if _, conn, _ := sess.(*session).link(); conn != nil {
		t.Fatal("the session was bound to a connection that did not prove the runner's key")
	}
	if _, err := sess.Exec(context.Background(), "true", 10*time.Second); !errors.Is(err, agents.ErrSandboxLost) {
		t.Fatalf("Exec = %v, want lost after the grace period", err)
	}
}

// A runner that comes back without a session it held (it restarted) does
// not get that session's calls: the session is lost at once, not after
// the grace period, and nothing is sent again.
func TestReconnect_SessionTheRunnerNoLongerHasIsLost(t *testing.T) {
	k := newKit(t, Options{Grace: time.Hour})
	c := k.tenant()
	f := k.connectFake(c, NewRunner{MaxSessions: 1}, proto.HelloParams{})
	d := &dropper{}
	d.install(f)
	sess := openOn(t, k, c.TenantID)
	d.drop.Store(true)
	done := execAsync(sess, "echo hi")
	eventually(t, "the fake to drop its connection", func() bool { return len(d.seen()) == 1 && !d.drop.Load() })
	if err := k.reconnect(f, proto.HelloParams{}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, agents.ErrSandboxLost) {
		t.Fatalf("Exec = %v, want lost", err)
	}
	if len(d.seen()) != 1 {
		t.Fatalf("the command was sent %d times to a runner that lost its session", len(d.seen()))
	}
	eventually(t, "the slot to be freed", func() bool { return k.svc.hub.info(c.TenantID)[f.id].sessions == 0 })
}
