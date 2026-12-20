package agents

// Scenarios for sandbox phase R3: an agent run that is using a sandbox
// survives its runner's connection dropping, Kit being killed, and Kit
// shutting down, without losing kept files and without running anything
// twice. Exported so the external test package can run each one against
// the fake sandbox and against a real runner with bubblewrap.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
)

// countOnce appends one line to a kept file, slowly enough to be cut off
// in the middle, and prints how many lines the file has. Had it run
// twice, the count would say so.
const countOnce = "sleep 0.8; echo ran >> ../keep/agent/count.txt; wc -l < ../keep/agent/count.txt"

// midFlight runs fn a moment after model call n is answered: while the
// tool call that answer asked for is running.
func (w *world) midFlight(n int, fn func()) chan struct{} {
	done := make(chan struct{})
	w.llm.onCall = func(i int) {
		if i == n {
			time.AfterFunc(300*time.Millisecond, func() {
				fn()
				close(done)
			})
		}
	}
	w.t.Cleanup(func() { w.llm.onCall = nil })
	return done
}

func (w *world) jobOf(run Run) (status string, claimed bool, recovered bool) {
	w.t.Helper()
	err := w.pool.QueryRow(w.ctx, `
		SELECT status, claim_token IS NOT NULL, recovered_at IS NOT NULL FROM jobs
		WHERE tenant_id = $1 AND id = $2`, w.tenant.ID, run.JobID).Scan(&status, &claimed, &recovered)
	if err != nil {
		w.t.Fatalf("loading job: %v", err)
	}
	return status, claimed, recovered
}

// newProcess stands for the Kit process that replaces this one: a
// scheduler of its own (the old one may still be stuck in a killed run),
// the redeployed sandbox service, and a workspace layer that is not
// draining.
func (w *world) newProcess(sut SandboxUnderTest, crash bool) *scheduler.Scheduler {
	w.t.Helper()
	w.useSandbox(sut.Redeploy(crash))
	w.svc.work.mu.Lock()
	w.svc.work.draining = false
	w.svc.work.mu.Unlock()
	return scheduler.New(w.pool, nil, w.loop)
}

// ScenarioDropMidCommand: the runner's connection drops while a command
// is running and comes back inside the grace period. The run carries on,
// the model gets the command's own result, and the command ran once.
func ScenarioDropMidCommand(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Counter", toolBash)
	w.assign("Count once", a.UserID)
	w.llm.script(
		callTool(toolBash, map[string]any{"command": countOnce}),
		callTool(toolBash, map[string]any{"command": "wc -l < ../keep/agent/count.txt"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Counted.", "outcome": OutcomeDone}),
	)
	cut := w.midFlight(1, sut.Blip)
	w.runDue()
	<-cut

	run := w.onlyRun()
	if run.Status != StatusCompleted {
		t.Fatalf("run = %s (%q), want completed across the drop", run.Status, run.Error)
	}
	calls := w.llm.calls()
	if len(calls) != 3 {
		t.Fatalf("model calls = %d, want 3", len(calls))
	}
	for i := 1; i <= 2; i++ {
		if got := lastToolResult(t, calls[i]); !strings.HasSuffix(strings.TrimSpace(got), "stdout:\n1") {
			t.Errorf("tool result before call %d = %q, want the count 1", i+1, got)
		}
	}
	if got := w.kept()["agent:count.txt"]; got != "ran\n" {
		t.Errorf("kept count.txt = %q, want one line: the command ran once", got)
	}
	if sut.Opened() != 1 || sut.Live() != 0 {
		t.Errorf("sandbox sessions: %d opened, %d live; want the one session, closed", sut.Opened(), sut.Live())
	}
}

// ScenarioRunnerGone: the runner goes away and does not come back inside
// the grace period. The run gets the lost-sandbox path it always had,
// and the session no longer holds a slot.
func ScenarioRunnerGone(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Counter", toolBash)
	w.assign("Count once", a.UserID)
	w.llm.script(
		callTool(toolBash, map[string]any{"command": "sleep 2; echo late"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Lost my sandbox.", "outcome": OutcomeDone}),
	)
	gone := w.midFlight(1, sut.Vanish)
	w.runDue()
	<-gone

	calls := w.llm.calls()
	if len(calls) != 2 {
		t.Fatalf("model calls = %d, want 2", len(calls))
	}
	if got := lastToolResult(t, calls[1]); !strings.Contains(got, "sandbox was lost") {
		t.Errorf("tool result after the runner went away = %q, want the lost-sandbox message", got)
	}
	if run := w.onlyRun(); run.Status != StatusCompleted {
		t.Errorf("run = %s (%q)", run.Status, run.Error)
	}
	if sut.Live() != 0 {
		t.Errorf("%d session still live after the grace period; its slot must be freed", sut.Live())
	}
}

// ScenarioShutdownAndResume: Kit is told to stop while a run has a
// sandbox open. Before shutdown returns, the run's keep/ folder is saved
// through sync-back and the run is handed off, still running. The next
// process carries it on in the same sandbox, told what happened, and
// nothing is saved or run twice.
func ScenarioShutdownAndResume(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Note Taker", toolBash, toolWriteFile)
	tk := w.assign("Take notes", a.UserID)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/notes.md", "content": "v1\n"}),
		callTool(toolBash, map[string]any{"command": "echo scratch > scratch.txt && ln -s /etc/passwd ../keep/agent/link"}),
	)
	thinking, letGo := make(chan struct{}), make(chan struct{})
	w.llm.onCall = func(n int) {
		if n == 3 { // the model is "thinking" when the signal arrives
			close(thinking)
			<-letGo
		}
	}
	stretch := make(chan struct{})
	go func() {
		w.runDue()
		close(stretch)
	}()
	<-thinking

	ctx, cancel := context.WithTimeout(w.ctx, 20*time.Second)
	defer cancel()
	if n := w.svc.work.shutdown(ctx); n != 1 {
		t.Fatalf("shutdown handed off %d runs, want 1", n)
	}
	// Shutdown has returned: this is all there is before the process exits.
	if got := w.kept()["agent:notes.md"]; got != "v1\n" {
		t.Fatalf("after shutdown, kept notes.md = %q; keep/ must be saved before exit", got)
	}
	if _, bad := w.kept()["agent:link"]; bad {
		t.Fatal("shutdown's save kept a symlink: it must apply every sync-back check")
	}
	<-stretch
	close(letGo)
	w.llm.onCall = nil
	time.Sleep(200 * time.Millisecond) // the abandoned model call's handler ends
	run := w.onlyRun()
	if run.Status != StatusRunning {
		t.Fatalf("handed-off run = %s (%q), want still running", run.Status, run.Error)
	}
	if status, claimed, _ := w.jobOf(run); status != string(models.JobStatusActive) || claimed {
		t.Fatalf("handed-off job: status %s, claimed %v; want back in the queue, unclaimed", status, claimed)
	}
	if sut.Opened() != 1 || sut.Live() != 1 {
		t.Fatalf("sandbox sessions: %d opened, %d live; want the run's sandbox left standing", sut.Opened(), sut.Live())
	}
	// While Kit is stopping, nothing opens a sandbox.
	if _, err := w.svc.work.session(w.ctx, &workspace{run: &run}); err == nil {
		t.Fatal("a sandbox was opened during shutdown")
	}

	next := w.newProcess(sut, false)
	w.llm.script(
		callTool(toolBash, map[string]any{"command": "cat scratch.txt && echo more >> ../keep/agent/notes.md"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Notes taken.", "outcome": OutcomeDone}),
	)
	before := len(w.llm.calls())
	next.ProcessDueTasksForTenantForTest(w.ctx, w.tenant.ID)

	run = w.onlyRun()
	if run.Status != StatusCompleted {
		t.Fatalf("resumed run = %s (%q), want completed", run.Status, run.Error)
	}
	calls := w.llm.calls()[before:]
	if len(calls) != 2 {
		t.Fatalf("the resumed stretch made %d model calls, want 2", len(calls))
	}
	prompt := requestText(t, calls[0])
	for _, want := range []string{"Kit was restarted", "the one you had", "keep/agent/notes.md"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the resumed run's prompt is missing %q", want)
		}
	}
	if got := lastToolResult(t, calls[1]); !strings.Contains(got, "scratch") {
		t.Errorf("the resumed run's sandbox lost its scratch file: %q", got)
	}
	if got := w.kept()["agent:notes.md"]; got != "v1\nmore\n" {
		t.Errorf("kept notes.md = %q, want the shutdown's save plus the resumed run's line, once each", got)
	}
	if n := w.versions(a.UserID, "notes.md"); n != 2 {
		t.Errorf("notes.md has %d versions, want 2: one saved at shutdown, one at the end, none twice", n)
	}
	if sut.Opened() != 1 || sut.Live() != 0 {
		t.Errorf("sandbox sessions: %d opened, %d live; want the same one throughout, closed at the end", sut.Opened(), sut.Live())
	}
	_, events := w.taskNow(tk.ID)
	if notes := strings.Join(commentsBy(events, a.UserID), "\n"); strings.Count(notes, "Notes taken.") != 1 {
		t.Errorf("the run's summary should be posted once; comments:\n%s", notes)
	}
}

func (w *world) versions(agentID uuid.UUID, path string) int {
	w.t.Helper()
	f := w.ownFile(agentID, path)
	var n int
	err := w.pool.QueryRow(w.ctx,
		`SELECT count(*) FROM file_versions WHERE tenant_id = $1 AND file_id = $2`, w.tenant.ID, f.ID).Scan(&n)
	if err != nil {
		w.t.Fatalf("counting versions: %v", err)
	}
	return n
}

// killed is a stretch left behind by a Kit process that died: started on
// its own goroutine, cut off mid-command, and never heard from again
// until the test ends.
type killed struct {
	done chan struct{}
	stop context.CancelFunc
}

// killMidCommand starts the due run and "kills" Kit while the tool call
// answered at model call n is running. The scheduler's stuck-row recovery
// is then applied, as it is when the next process finds the claim stale.
func (w *world) killMidCommand(sut SandboxUnderTest, n int) (*scheduler.Scheduler, *killed) {
	w.t.Helper()
	ctx, cancel := context.WithCancel(w.ctx)
	k := &killed{done: make(chan struct{}), stop: cancel}
	var next *scheduler.Scheduler
	dead := w.midFlight(n, func() { next = w.newProcess(sut, true) })
	go func() {
		w.sched.ProcessDueTasksForTenantForTest(ctx, w.tenant.ID)
		close(k.done)
	}()
	<-dead
	w.llm.onCall = nil
	w.t.Cleanup(func() {
		cancel()
		sut.Release()
		<-k.done
	})
	// The dead process's owner lease runs out; then the scheduler finds
	// its claim abandoned and hands the job back.
	time.Sleep(1200 * time.Millisecond)
	if _, err := models.RecoverStuckTasksForTenants(w.ctx, w.pool, []uuid.UUID{w.tenant.ID}, 0); err != nil {
		w.t.Fatalf("recovering stuck jobs: %v", err)
	}
	return next, k
}

// ScenarioCrashAndResume: Kit is killed while a command runs. The next
// process resumes the run in the same sandbox, is given the command's
// result once, and the command is not run again.
func ScenarioCrashAndResume(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Counter", toolBash, toolWriteFile)
	w.assign("Count once", a.UserID)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/notes.md", "content": "v1\n"}),
		callTool(toolBash, map[string]any{"command": countOnce}),
	)
	next, _ := w.killMidCommand(sut, 2)
	run := w.onlyRun()
	if status, claimed, recovered := w.jobOf(run); run.Status != StatusRunning || status != string(models.JobStatusActive) || claimed || !recovered {
		t.Fatalf("after the kill: run %s, job %s claimed=%v recovered=%v", run.Status, status, claimed, recovered)
	}

	w.llm.script(
		callTool(toolBash, map[string]any{"command": "wc -l < ../keep/agent/count.txt"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Counted.", "outcome": OutcomeDone}),
	)
	before := len(w.llm.calls())
	next.ProcessDueTasksForTenantForTest(w.ctx, w.tenant.ID)

	run = w.onlyRun()
	if run.Status != StatusCompleted {
		t.Fatalf("resumed run = %s (%q), want completed", run.Status, run.Error)
	}
	calls := w.llm.calls()[before:]
	if len(calls) != 2 {
		t.Fatalf("the resumed stretch made %d model calls, want 2", len(calls))
	}
	prompt := requestText(t, calls[0])
	for _, want := range []string{"Kit was restarted", "the one you had", "bash", "was not run again", "exit code 0"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the resumed run's prompt is missing %q", want)
		}
	}
	if got := lastToolResult(t, calls[1]); !strings.HasSuffix(strings.TrimSpace(got), "stdout:\n1") {
		t.Errorf("count after the resume = %q, want 1", got)
	}
	kept := w.kept()
	if kept["agent:count.txt"] != "ran\n" {
		t.Errorf("kept count.txt = %q, want one line: the command ran exactly once", kept["agent:count.txt"])
	}
	if kept["agent:notes.md"] != "v1\n" {
		t.Errorf("kept notes.md = %q, want it intact", kept["agent:notes.md"])
	}
	if sut.Opened() != 1 || sut.Live() != 0 {
		t.Errorf("sandbox sessions: %d opened, %d live; want the same one throughout, closed", sut.Opened(), sut.Live())
	}
}

// ScenarioCrashUnsafeEndsCleanly: Kit is killed with a call outside the
// sandbox unrecorded. Kit cannot know whether it happened, so the run is
// not resumed and nothing is repeated: it ends as interrupted, with the
// kept files its sandbox still held saved through sync-back.
func ScenarioCrashUnsafeEndsCleanly(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Commenter", toolBash, toolWriteFile, "add_task_comment")
	tk := w.assign("Comment once", a.UserID)
	both := callTool("add_task_comment", map[string]any{"task_id": tk.ID.String(), "content": "Posted exactly once."})
	both.Content = append(both.Content, callTool(toolBash, map[string]any{"command": countOnce}).Content...)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/notes.md", "content": "v1\n"}),
		both,
	)
	next, _ := w.killMidCommand(sut, 2)
	before := len(w.llm.calls())
	next.ProcessDueTasksForTenantForTest(w.ctx, w.tenant.ID)

	run := w.onlyRun()
	if run.Status != StatusFailed || !strings.Contains(run.Error, "interrupted") {
		t.Fatalf("run = %s (%q), want failed as interrupted", run.Status, run.Error)
	}
	if n := len(w.llm.calls()) - before; n != 0 {
		t.Fatalf("the model was called %d more times for a run that must not resume", n)
	}
	_, events := w.taskNow(tk.ID)
	if n := strings.Count(strings.Join(commentsBy(events, a.UserID), "\n"), "Posted exactly once."); n != 1 {
		t.Errorf("the comment was posted %d times, want once", n)
	}
	kept := w.kept()
	if kept["agent:notes.md"] != "v1\n" || kept["agent:count.txt"] != "ran\n" {
		t.Errorf("kept files = %v; want what the sandbox held saved when the run ended", kept)
	}
	if sut.Live() != 0 {
		t.Errorf("%d session live after the run ended", sut.Live())
	}
}

// ScenarioCrashCorruptTurnEndsCleanly: Kit is killed and the last model
// turn in the session cannot be read. The run used to be left 'running'
// with an error returned to the scheduler, which recovered it to fail the
// same way every cycle. It now ends as interrupted, its kept files saved.
func ScenarioCrashCorruptTurnEndsCleanly(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Counter", toolBash, toolWriteFile)
	w.assign("Count once", a.UserID)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/notes.md", "content": "v1\n"}),
		callTool(toolBash, map[string]any{"command": countOnce}),
	)
	next, _ := w.killMidCommand(sut, 2)
	run := w.onlyRun()
	if _, err := w.pool.Exec(w.ctx, `
		UPDATE session_events SET data = '"not a turn"'::jsonb
		WHERE tenant_id = $1 AND session_id = $2 AND event_type = 'assistant_turn'`,
		w.tenant.ID, *run.SessionID); err != nil {
		t.Fatalf("corrupting the session: %v", err)
	}
	before := len(w.llm.calls())
	next.ProcessDueTasksForTenantForTest(w.ctx, w.tenant.ID)

	run = w.onlyRun()
	if run.Status != StatusFailed || !strings.Contains(run.Error, "interrupted") {
		t.Fatalf("run = %s (%q), want failed as interrupted, not left running", run.Status, run.Error)
	}
	if n := len(w.llm.calls()) - before; n != 0 {
		t.Fatalf("the model was called %d more times for a run that must not resume", n)
	}
	if status, claimed, _ := w.jobOf(run); status == string(models.JobStatusActive) || claimed {
		t.Errorf("job = %s claimed=%v: the run would be picked up and fail again every cycle", status, claimed)
	}
	if kept := w.kept(); kept["agent:notes.md"] != "v1\n" {
		t.Errorf("kept files = %v; want what the sandbox held saved", kept)
	}
	if sut.Live() != 0 {
		t.Errorf("%d session live after the run ended", sut.Live())
	}
}

// ScenarioCrashSandboxGone: Kit is killed and the sandbox does not
// survive either. The resumed run is told so, gets a fresh sandbox with
// its kept files as they were last saved, and nothing of the lost one.
func ScenarioCrashSandboxGone(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Note Taker", toolBash, toolWriteFile)
	w.assign("First notes", a.UserID)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/notes.md", "content": "saved\n"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Saved.", "outcome": OutcomeDone}),
	)
	w.runDue()

	w.assign("More notes", a.UserID)
	w.llm.script(
		callTool(toolBash, map[string]any{"command": "echo unsaved >> ../keep/agent/notes.md && echo scratch > scratch.txt"}),
		callTool(toolBash, map[string]any{"command": "sleep 0.8; echo late"}),
	)
	next, _ := w.killMidCommand(sut, 4)
	sut.LoseSessions()

	w.llm.script(
		callTool(toolBash, map[string]any{"command": "cat ../keep/agent/notes.md; ls"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Carried on.", "outcome": OutcomeDone}),
	)
	before := len(w.llm.calls())
	next.ProcessDueTasksForTenantForTest(w.ctx, w.tenant.ID)

	runs := w.runs()
	if last := runs[len(runs)-1]; last.Status != StatusCompleted {
		t.Fatalf("resumed run = %s (%q), want completed", last.Status, last.Error)
	}
	calls := w.llm.calls()[before:]
	if len(calls) != 2 {
		t.Fatalf("the resumed stretch made %d model calls, want 2", len(calls))
	}
	if prompt := requestText(t, calls[0]); !strings.Contains(prompt, "did not survive the restart") {
		t.Error("the resumed run was not told its sandbox is gone")
	}
	got := lastToolResult(t, calls[1])
	if !strings.Contains(got, "saved") || strings.Contains(got, "unsaved") || strings.Contains(got, "scratch") {
		t.Errorf("the fresh sandbox shows %q; want the kept file as last saved and nothing of the lost sandbox", got)
	}
	if got := w.kept()["agent:notes.md"]; got != "saved\n" {
		t.Errorf("kept notes.md = %q, want the last saved version", got)
	}
	if sut.Opened() != 3 || sut.Live() != 0 {
		t.Errorf("sandbox sessions: %d opened, %d live; want a fresh one for the resumed run, all closed", sut.Opened(), sut.Live())
	}
}
