package sandbox

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox/proto"
	"github.com/mrdon/kit/internal/sandbox/runner"
)

// Phase R3 against a real runner and real bubblewrap sandboxes: dropped
// connections, the grace period, a replaced Kit process, the owner lease.

// countCmd appends one line to a file, after a pause long enough to cut
// the connection in, and prints how many lines the file has. If it ever
// ran twice the count would say so.
const countCmd = "sleep 0.6; echo ran >> count.txt; wc -l < count.txt"

func lines(t *testing.T, sess agents.SandboxSession) string {
	t.Helper()
	res, err := sess.Exec(context.Background(), "wc -l < count.txt", 10*time.Second)
	if err != nil {
		t.Fatalf("counting: %v", err)
	}
	return strings.TrimSpace(res.Stdout)
}

// The connection drops while a command runs and comes back inside the
// grace period: the caller gets the command's own result, and the command
// ran exactly once.
func TestDrop_CommandRunsOnceAndItsResultSurvives(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	r := k.startRunner(c, NewRunner{})
	ctx := context.Background()
	sess := openOn(t, k, c.TenantID)

	type out struct {
		res agents.SandboxExecResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := sess.Exec(ctx, countCmd, 20*time.Second)
		done <- out{res, err}
	}()
	time.Sleep(200 * time.Millisecond) // the command is running
	k.svc.cut(r.id)
	got := <-done
	if got.err != nil {
		t.Fatalf("Exec across a dropped connection: %v", got.err)
	}
	if strings.TrimSpace(got.res.Stdout) != "1" || got.res.ExitCode != 0 {
		t.Fatalf("result = %+v, want the command's own output, 1", got.res)
	}
	if n := lines(t, sess); n != "1" {
		t.Fatalf("the command ran %s times, want once", n)
	}
	// A write and a listing go through the same path.
	if err := sess.WriteFile(ctx, "keep/after.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	files, err := sess.ChangedFiles(ctx, "keep")
	if err != nil || !slices.ContainsFunc(files, func(f agents.SandboxFile) bool { return f.Path == "keep/after.txt" }) {
		t.Fatalf("ChangedFiles after the drop = %+v, %v", files, err)
	}
	t.Log("RAN AGAINST A REAL RUNNER: bubblewrap sandbox")
}

// The runner does not come back inside the grace period: the session is
// lost, its slot is free again, and its row says lost.
func TestDrop_PastGraceTheSessionIsLostAndItsSlotFreed(t *testing.T) {
	k := newKit(t, Options{Grace: 400 * time.Millisecond})
	c := k.tenant()
	r := k.startRunner(c, NewRunner{MaxSessions: 1})
	ctx := context.Background()
	sess := openOn(t, k, c.TenantID)
	r.stop()
	<-r.done

	start := time.Now()
	_, err := sess.Exec(ctx, "true", 10*time.Second)
	if !errors.Is(err, agents.ErrSandboxLost) {
		t.Fatalf("Exec after the runner went away for good = %v, want lost", err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("the caller waited %s for a 400ms grace period", waited)
	}
	if n := len(k.svc.hub.sessionsOf(r.id)); n != 0 {
		t.Fatalf("the hub still holds %d session for the runner", n)
	}
	eventually(t, "the row to be marked lost", func() bool {
		row, _ := getSession(ctx, k.pool, c.TenantID, mustUUID(sess.ID()))
		return row != nil && row.Status == statusLost
	})
	// The same runner, back later, has its one slot free.
	k.run(c, r.state, r.id, runner.Config{})
	fresh, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID})
	if err != nil {
		t.Fatalf("the slot was not freed: %v", err)
	}
	_ = fresh.Close(ctx)
	t.Log("RAN AGAINST A REAL RUNNER: bubblewrap sandbox")
}

// Kit stays away longer than the runner's grace period: the runner
// destroys the sessions nobody is driving, files and all.
func TestDrop_RunnerDestroysSessionsKitNeverCameBackFor(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	requireBwrap(t)
	state, id := k.register(c, NewRunner{})
	r := k.run(c, state, id, runner.Config{Grace: 500 * time.Millisecond})
	sess := openOn(t, k, c.TenantID)
	dir := r.SessionDir(sess.ID())
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	k.down()
	eventually(t, "the runner to destroy the orphaned session", func() bool {
		_, err := os.Stat(dir)
		return os.IsNotExist(err) && len(r.Sessions()) == 0
	})
	t.Log("RAN AGAINST A REAL RUNNER: bubblewrap sandbox")
}

func owner(t *testing.T, k *kit, tenantID uuid.UUID, id string) string {
	t.Helper()
	var o string
	err := k.pool.QueryRow(context.Background(),
		`SELECT COALESCE(owner_id, '') FROM sandbox_sessions WHERE tenant_id = $1 AND id = $2`, tenantID, id).Scan(&o)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func reattach(t *testing.T, svc *Service, req agents.SandboxOpenRequest) (agents.SandboxSession, *agents.SandboxInterrupted) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		sess, in, err := svc.Sandbox().(agents.SandboxResumer).Reattach(context.Background(), req)
		if err == nil {
			return sess, in
		}
		if !errors.Is(err, agents.ErrSandboxOwned) || time.Now().After(deadline) {
			t.Fatalf("Reattach: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Kit is killed while a command runs and a new process starts against
// the same database and runner. The new process takes the session over
// once the dead one's lease runs out, gets the command's result once,
// and the command is not run again. The dead process's handle is dead.
func TestRedeploy_NewProcessTakesTheSessionOver(t *testing.T) {
	opts := Options{LeaseTTL: 600 * time.Millisecond, ReattachWait: 10 * time.Second}
	k := newKit(t, opts)
	c := k.tenant()
	k.startRunner(c, NewRunner{})
	ctx := context.Background()
	req := agents.SandboxOpenRequest{TenantID: c.TenantID, RunID: uuid.New()}
	first, err := k.svc.Sandbox().Open(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.WriteFile(ctx, "keep/notes.md", []byte("mine")); err != nil {
		t.Fatal(err)
	}
	oldDone := make(chan error, 1)
	go func() {
		_, err := first.Exec(ctx, countCmd, 20*time.Second)
		oldDone <- err
	}()
	time.Sleep(200 * time.Millisecond)
	old := k.redeploy(opts, true)

	// While the dead process's lease is live nobody else may own it.
	if _, _, err := k.svc.Sandbox().(agents.SandboxResumer).Reattach(ctx, req); !errors.Is(err, agents.ErrSandboxOwned) {
		t.Fatalf("Reattach under a live lease = %v, want ErrSandboxOwned", err)
	}
	sess, interrupted := reattach(t, k.svc, req)
	if sess == nil {
		t.Fatal("the session was not there to re-attach")
	}
	defer sess.Close(ctx)
	if sess.ID() != first.ID() {
		t.Fatalf("re-attached %s, want the run's own session %s", sess.ID(), first.ID())
	}
	if interrupted == nil || interrupted.Result == nil || strings.TrimSpace(interrupted.Result.Stdout) != "1" {
		t.Fatalf("the interrupted command's outcome = %+v, want its result", interrupted)
	}
	if n := lines(t, sess); n != "1" {
		t.Fatalf("the command ran %s times across the redeploy, want once", n)
	}
	if data, err := sess.ReadFile(ctx, "keep/notes.md"); err != nil || string(data) != "mine" {
		t.Fatalf("kept file after the redeploy = %q, %v", data, err)
	}
	if got := owner(t, k, c.TenantID, sess.ID()); got != k.svc.owner || got == old.owner {
		t.Fatalf("owner = %q, want the new process %q", got, k.svc.owner)
	}
	// The dead process's call never returned. Let it go now, as lost.
	select {
	case err := <-oldDone:
		t.Fatalf("a call in the killed process returned: %v", err)
	default:
	}
	old.ReleaseHalted()
	if err := <-oldDone; !errors.Is(err, agents.ErrSandboxLost) {
		t.Fatalf("the dead process's call = %v, want lost", err)
	}
	if _, err := first.Exec(ctx, "true", time.Second); !errors.Is(err, agents.ErrSandboxLost) {
		t.Fatalf("the dead process's handle still works: %v", err)
	}
	// Closing the dead process's handle touches nothing of the new owner's.
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := lines(t, sess); n != "1" {
		t.Fatalf("the old handle's Close reached the new owner's sandbox: count %s", n)
	}
	if row, _ := getSession(ctx, k.pool, c.TenantID, mustUUID(sess.ID())); row.Status != statusOpen {
		t.Fatalf("the old handle's Close changed the row to %q", row.Status)
	}
	// Another tenant asking about the same run id gets nothing.
	if got, _, err := k.svc.Sandbox().(agents.SandboxResumer).Reattach(ctx, agents.SandboxOpenRequest{TenantID: uuid.New(), RunID: req.RunID}); err != nil || got != nil {
		t.Fatalf("Reattach for another tenant = %v, %v", got, err)
	}
	t.Log("RAN AGAINST A REAL RUNNER: bubblewrap sandbox")
}

// A clean shutdown releases the lease: the next process takes the session
// at once, with nothing interrupted.
func TestRedeploy_CleanShutdownHandsTheSessionOver(t *testing.T) {
	opts := Options{LeaseTTL: time.Hour, ReattachWait: 10 * time.Second}
	k := newKit(t, opts)
	c := k.tenant()
	k.startRunner(c, NewRunner{})
	ctx := context.Background()
	req := agents.SandboxOpenRequest{TenantID: c.TenantID, RunID: uuid.New()}
	first, err := k.svc.Sandbox().Open(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Exec(ctx, "echo ran >> count.txt", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := first.(agents.SandboxDetacher).Detach(ctx); err != nil {
		t.Fatal(err)
	}
	if got := owner(t, k, c.TenantID, first.ID()); got != "" {
		t.Fatalf("owner after Detach = %q, want none", got)
	}
	k.redeploy(opts, false)
	sess, interrupted, err := k.svc.Sandbox().(agents.SandboxResumer).Reattach(ctx, req)
	if err != nil || sess == nil {
		t.Fatalf("Reattach after a clean shutdown = %v, %v", sess, err)
	}
	defer sess.Close(ctx)
	if interrupted != nil {
		t.Fatalf("nothing was in flight, got %+v", interrupted)
	}
	if n := lines(t, sess); n != "1" {
		t.Fatalf("count = %s", n)
	}
	t.Log("RAN AGAINST A REAL RUNNER: bubblewrap sandbox")
}

// Two Kit processes on one database: while one holds a session's lease
// and renews it, the other can never take it; and when it is free, of
// many that race for it exactly one wins.
func TestLease_NeverTwoOwners(t *testing.T) {
	opts := Options{LeaseTTL: 300 * time.Millisecond, ReattachWait: 200 * time.Millisecond}
	k := newKit(t, opts)
	c := k.tenant()
	f := k.connectFake(c, NewRunner{}, proto.HelloParams{})
	_ = f
	ctx := context.Background()
	req := agents.SandboxOpenRequest{TenantID: c.TenantID, RunID: uuid.New()}
	sess, err := k.svc.Sandbox().Open(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	other := New(k.pool, k.presence, opts)
	defer other.Close()
	deadline := time.Now().Add(4 * opts.LeaseTTL) // several lease lifetimes
	for time.Now().Before(deadline) {
		if _, _, err := other.Sandbox().(agents.SandboxResumer).Reattach(ctx, req); !errors.Is(err, agents.ErrSandboxOwned) {
			t.Fatalf("a second process took a live owner's session: %v", err)
		}
		if got := owner(t, k, c.TenantID, sess.ID()); got != k.svc.owner {
			t.Fatalf("owner = %q, want the first process", got)
		}
		time.Sleep(40 * time.Millisecond)
	}
	if err := sess.(agents.SandboxDetacher).Detach(ctx); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := range 16 {
		wg.Go(func() {
			ok, err := claimLease(ctx, k.pool, c.TenantID, mustUUID(sess.ID()), "racer-"+string(rune('a'+i)), time.Minute)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				won++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d processes won the lease, want exactly 1", won)
	}
}
