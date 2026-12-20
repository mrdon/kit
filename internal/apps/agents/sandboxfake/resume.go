package sandboxfake

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/mrdon/kit/internal/apps/agents"
)

// The fake's version of surviving a restart (docs/agent-sandbox.md,
// section 2). The fake has no runner and no connection; what it models is
// what the seam promises. A sandbox outlives the handle a run holds on
// it: a handle can be detached (a clean shutdown) or go dead (Crash: the
// Kit process died), and Reattach gives the run's next owner a new handle
// on the same sandbox. A command that was running when its handle died
// runs on to its end exactly once, and its result is handed over once.

// box is one sandbox as it stands on the "runner".
type box struct {
	mu     sync.Mutex
	closed bool
	// holder is the handle that owns the sandbox; nil after a detach or
	// a crash, until Reattach.
	holder *session
	// last is the newest handle, live or not: it knows the id and dir.
	last *session
	// lost: the sandbox is gone (Vanish).
	lost bool
	// exec is held while a command runs; pending is the outcome of one
	// whose caller was gone when it finished.
	exec    sync.Mutex
	pending *agents.SandboxInterrupted
}

var errSandboxClosed = errors.New("sandbox session is closed")

// usable says whether this handle may still act on its sandbox, after
// waiting out a Blip. A dead handle's call waits, as a call in a dead
// process never returns, until Release.
func (s *session) usable() error {
	s.owner.mu.Lock()
	stall := s.owner.stall
	s.owner.mu.Unlock()
	if stall > 0 {
		time.Sleep(stall)
	}
	s.box.mu.Lock()
	closed, lost, mine := s.box.closed, s.box.lost, s.box.holder == s
	s.box.mu.Unlock()
	switch {
	case lost:
		return agents.ErrSandboxLost
	case closed:
		return errSandboxClosed
	case !mine:
		<-s.owner.released
		return agents.ErrSandboxLost
	}
	return nil
}

// execOnce runs a command once. If the handle dies while it runs, the
// command carries on and its result waits for the next owner; if the
// caller gives up, the command is killed and that is its result.
func (s *session) execOnce(ctx context.Context, cmd string, timeout time.Duration) (agents.SandboxExecResult, error) {
	type out struct {
		res agents.SandboxExecResult
		err error
	}
	done := make(chan out, 1)
	s.box.exec.Lock()
	go func() {
		defer s.box.exec.Unlock()
		res, err := s.run(ctx, cmd, timeout)
		s.box.mu.Lock()
		if s.box.holder != s || ctx.Err() != nil {
			if ctx.Err() != nil {
				res.ExitCode, res.Killed = -1, "cancelled"
			}
			s.box.pending = &agents.SandboxInterrupted{Result: &res}
		}
		s.box.mu.Unlock()
		done <- out{res, err}
	}()
	o := <-done
	if err := s.usable(); err != nil {
		return agents.SandboxExecResult{}, err
	}
	return o.res, o.err
}

// Detach implements agents.SandboxDetacher: the handle lets go and the
// sandbox stays.
func (s *session) Detach(context.Context) error {
	s.box.mu.Lock()
	defer s.box.mu.Unlock()
	if s.box.holder == s {
		s.box.holder = nil
	}
	return nil
}

var _ agents.SandboxDetacher = (*session)(nil)

// Reattach implements agents.SandboxResumer.
func (f *Sandbox) Reattach(_ context.Context, req agents.SandboxOpenRequest) (agents.SandboxSession, *agents.SandboxInterrupted, error) {
	f.mu.Lock()
	bx := f.boxes[req.RunID]
	f.mu.Unlock()
	if bx == nil {
		return nil, nil, nil
	}
	bx.exec.Lock() // a command still running finishes first
	defer bx.exec.Unlock()
	bx.mu.Lock()
	defer bx.mu.Unlock()
	switch {
	case bx.closed || bx.lost:
		return nil, nil, nil
	case bx.holder != nil:
		return nil, nil, agents.ErrSandboxOwned
	}
	old := bx.last
	sess := &session{id: old.id, dir: old.dir, owner: f, box: bx}
	bx.holder, bx.last = sess, sess
	pending := bx.pending
	bx.pending = nil
	return sess, pending, nil
}

// Crash is the Kit process dying: every handle goes dead at once, with
// nothing saved or released. The sandboxes stand, and a command that is
// running runs on. Calls through a dead handle do not return until
// Release.
func (f *Sandbox) Crash() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, bx := range f.boxes {
		bx.mu.Lock()
		bx.holder = nil
		bx.mu.Unlock()
	}
}

// Release lets calls blocked on dead handles return, as lost.
func (f *Sandbox) Release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case <-f.released:
	default:
		close(f.released)
	}
}

// Blip makes every call wait d before it goes on, as calls do while a
// runner's connection is down and comes back inside the grace period.
// Zero ends it.
func (f *Sandbox) Blip(d time.Duration) {
	f.mu.Lock()
	f.stall = d
	f.mu.Unlock()
}

// Vanish is the runner going away for good: every sandbox is lost, and
// calls on them say so.
func (f *Sandbox) Vanish() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for run, bx := range f.boxes {
		bx.mu.Lock()
		bx.lost = true
		bx.mu.Unlock()
		delete(f.boxes, run)
	}
	f.live = map[string]bool{}
}

func (f *Sandbox) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, id)
	for run, bx := range f.boxes {
		if bx.last != nil && bx.last.id == id {
			delete(f.boxes, run)
		}
	}
}
