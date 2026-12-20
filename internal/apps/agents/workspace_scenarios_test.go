package agents

// Scenarios for an agent run's sandbox workspace and kept files. They are
// exported so the external test package can run each one against the
// in-process fake sandbox and against a real runner with bubblewrap (this
// package can import neither: both import it).

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/services"
)

// SandboxUnderTest is a sandbox a scenario runs against and how to look
// at it from outside.
type SandboxUnderTest struct {
	Sandbox Sandbox
	// Opened is how many sessions runs have opened; Live how many of
	// them are still open.
	Opened func() int
	Live   func() int

	// Phase R3. Blip: the runner's connection drops and comes back by
	// itself. Vanish: the runner is gone for good. LoseSessions: the
	// runner is there, but its sandboxes are not (it restarted).
	// Redeploy replaces the Kit process and returns the new one's
	// Sandbox: crash kills the old one with nothing saved or released,
	// otherwise it closes cleanly. Release ends the calls left blocked
	// in a killed process.
	Blip         func()
	Vanish       func()
	LoseSessions func()
	Redeploy     func(crash bool) Sandbox
	Release      func()
}

// SandboxFactory builds the sandbox for one scenario's tenant.
type SandboxFactory func(t *testing.T, pool *pgxpool.Pool, admin *services.Caller) SandboxUnderTest

// useSandbox wires a sandbox into the run path for this test.
func (w *world) useSandbox(sb Sandbox) {
	SetSandbox(sb)
	w.t.Cleanup(func() { SetSandbox(nil) })
}

func (w *world) start(f SandboxFactory) SandboxUnderTest {
	w.t.Helper()
	sut := f(w.t, w.pool, w.admin)
	w.useSandbox(sut.Sandbox)
	return sut
}

func (w *world) agentCaller(agentID uuid.UUID) *services.Caller {
	w.t.Helper()
	c, err := w.svc.agentCaller(w.ctx, w.tenant.ID, agentID)
	if err != nil {
		w.t.Fatalf("building agent caller: %v", err)
	}
	return c
}

// kept returns every live kept file of the tenant by "scope_kind:path",
// with its content.
func (w *world) kept() map[string]string {
	w.t.Helper()
	rows, err := w.pool.Query(w.ctx, `
		SELECT f.scope_kind, f.path, b.bytes
		FROM files f
		JOIN file_versions v ON v.tenant_id = f.tenant_id AND v.id = f.current_version_id
		JOIN file_blobs b ON b.tenant_id = v.tenant_id AND b.sha256 = v.sha256
		WHERE f.tenant_id = $1 AND f.deleted_at IS NULL`, w.tenant.ID)
	if err != nil {
		w.t.Fatalf("listing kept files: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var kind, path string
		var data []byte
		if err := rows.Scan(&kind, &path, &data); err != nil {
			w.t.Fatalf("scanning kept file: %v", err)
		}
		out[kind+":"+path] = string(data)
	}
	return out
}

// ownFile loads one of an agent's own kept files.
func (w *world) ownFile(agentID uuid.UUID, path string) *filestore.File {
	w.t.Helper()
	f, err := filestore.New(w.pool).Get(w.ctx, w.tenant.ID, filestore.Scope{Kind: filestore.ScopeAgent, ID: agentID}, path)
	if err != nil {
		w.t.Fatalf("loading kept file %s: %v", path, err)
	}
	return f
}

// lastToolResult is the text of the last tool result a model request
// carried: what the previous tool call returned.
func lastToolResult(t *testing.T, req anthropic.Request) string {
	t.Helper()
	for i := len(req.Messages) - 1; i >= 0; i-- {
		blocks := req.Messages[i].Content
		for j := len(blocks) - 1; j >= 0; j-- {
			if blocks[j].Type == "tool_result" {
				return fmt.Sprint(blocks[j].Content)
			}
		}
	}
	t.Fatalf("the request carries no tool result")
	return ""
}

func shortID(id uuid.UUID) string { return services.ShortID(id.String()) }

const overCapBytes = filestore.MaxFileBytes + 1<<20

// ScenarioKeptFiles is the R2 acceptance test: a run writes
// keep/agent/x.csv with the workspace tools; the next run sees it in its
// index and reads it. Along the way the first run also leaves a symlink
// and an over-cap file under keep/ and tries to write outside the
// workspace, and none of that is kept.
func ScenarioKeptFiles(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Lead Keeper", toolBash, toolReadFile, toolWriteFile, toolEditFile, toolGlob)

	first := w.assign("Score this week's leads", a.UserID)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/x.csv", "content": "name,score\nada,1\n"}),
		callTool(toolBash, map[string]any{"command": "printf 'grace,2\\n' >> ../keep/agent/x.csv && " +
			"ln -s /etc/passwd ../keep/agent/link && " +
			"head -c " + strconv.Itoa(overCapBytes) + " /dev/zero > ../keep/agent/big.bin && " +
			"echo scratch > note.txt && cat ../keep/agent/x.csv"}),
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/../../../escape.csv", "content": "out"}),
		callTool(toolEditFile, map[string]any{"path": "/workspace/keep/agent/x.csv", "old_string": "ada,1", "new_string": "ada,3"}),
		callTool(toolGlob, map[string]any{"pattern": "keep/**/*.csv"}),
		callTool(toolFinishTaskRun, map[string]any{
			"summary": "Scored the leads.", "outcome": OutcomeDone,
			"files": []any{map[string]any{"path": "keep/agent/x.csv", "note": "Lead scores, one row per lead"}},
		}),
	)
	w.runDue()

	run1 := w.onlyRun()
	if run1.Status != StatusCompleted {
		t.Fatalf("first run = %s (%q), want completed", run1.Status, run1.Error)
	}
	calls := w.llm.calls()
	if len(calls) != 6 {
		t.Fatalf("model calls = %d, want 6", len(calls))
	}
	for i, want := range map[int]string{
		2: "grace,2",             // bash output came back
		3: "outside the sandbox", // the escape was refused by the tool
		4: "Edited keep/agent/x.csv",
		5: "keep/agent/x.csv", // glob found it
	} {
		if got := lastToolResult(t, calls[i]); !strings.Contains(got, want) {
			t.Errorf("tool result before call %d = %q, want it to contain %q", i+1, got, want)
		}
	}

	kept := w.kept()
	if got := kept["agent:x.csv"]; got != "name,score\nada,3\ngrace,2\n" {
		t.Errorf("kept x.csv = %q", got)
	}
	if len(kept) != 1 {
		t.Errorf("kept files = %v, want only agent:x.csv (no symlink, no over-cap file, nothing from tmp/)", keys(kept))
	}
	file := w.ownFile(a.UserID, "x.csv")
	if file.Note != "Lead scores, one row per lead" || file.RunID == nil || *file.RunID != run1.ID {
		t.Errorf("x.csv note %q, run %v; want the note from finish_task_run and run %s", file.Note, file.RunID, run1.ID)
	}
	_, events := w.taskNow(first.ID)
	notes := strings.Join(commentsBy(events, a.UserID), "\n")
	for _, want := range []string{`"keep/agent/link" was not kept`, "symbolic link", `"keep/agent/big.bin" was not kept`, "cap for one file"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the task should say what was not kept (%q); comments:\n%s", want, notes)
		}
	}
	if sut.Opened() != 1 || sut.Live() != 0 {
		t.Errorf("sandbox sessions: %d opened, %d live; want one per run, closed when it ended", sut.Opened(), sut.Live())
	}
	if d := w.svc.SandboxTime(w.ctx, w.tenant.ID, run1.ID); d <= 0 {
		t.Errorf("sandbox time on the run = %s, want it recorded", d)
	}

	// The next run is told the file exists, and reads it.
	w.assign("Follow up on the best lead", a.UserID)
	w.llm.script(
		callTool(toolReadFile, map[string]any{"path": "keep/agent/x.csv"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Followed up.", "outcome": OutcomeDone}),
	)
	w.runDue()
	calls = w.llm.calls()
	if len(calls) != 8 {
		t.Fatalf("model calls = %d, want 8", len(calls))
	}
	prompt := requestText(t, calls[6])
	for _, want := range []string{"keep/agent/x.csv", "Lead scores, one row per lead", shortID(run1.ID), "/workspace/keep/"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the next run's prompt should carry the kept-file index and layout; missing %q", want)
		}
	}
	if strings.Contains(prompt, "grace,2") {
		t.Error("the index must not carry file contents")
	}
	if got := lastToolResult(t, calls[7]); !strings.Contains(got, "ada,3") || !strings.Contains(got, "grace,2") {
		t.Errorf("the next run read %q, want the kept file's content", got)
	}
	if sut.Opened() != 2 || sut.Live() != 0 {
		t.Errorf("sandbox sessions: %d opened, %d live; want a new one for the second run, closed", sut.Opened(), sut.Live())
	}
}

// ScenarioLazyAndClosedOnEveryExit: a run that never calls a workspace
// tool opens no sandbox; one that does opens exactly one, and it is
// closed, with its kept files saved, however the run ends: without
// finish_task_run, and with its context cancelled under it.
func ScenarioLazyAndClosedOnEveryExit(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Tidy Agent", toolWriteFile, toolReadFile, toolBash)

	w.assign("No code needed", a.UserID)
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Nothing to run.", "outcome": OutcomeDone}))
	w.runDue()
	if sut.Opened() != 0 {
		t.Fatalf("a run that called no workspace tool opened %d sandboxes", sut.Opened())
	}
	if d := w.svc.SandboxTime(w.ctx, w.tenant.ID, w.runs()[0].ID); d != 0 {
		t.Errorf("sandbox time = %s for a run with no sandbox", d)
	}

	// Ends without finish_task_run: the fallback path.
	w.assign("Stops early", a.UserID)
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/early.txt", "content": "half done"}),
		callTool(toolBash, map[string]any{"command": "cat ../keep/agent/early.txt"}),
		say("I think that's it."),
	)
	w.runDue()
	runs := w.runs()
	if runs[1].Status != StatusFailed {
		t.Fatalf("run without finish = %s, want failed", runs[1].Status)
	}
	if sut.Opened() != 1 || sut.Live() != 0 {
		t.Fatalf("after a run that stopped without finishing: %d opened, %d live; want 1 and 0", sut.Opened(), sut.Live())
	}
	early := w.ownFile(a.UserID, "early.txt")
	if w.kept()["agent:early.txt"] != "half done" || early.RunID == nil || *early.RunID != runs[1].ID {
		t.Errorf("a failed run's kept file must still be saved, marked with that run; got %v", w.kept())
	}
	if early.Note != createdByNote(runs[1].ID) {
		t.Errorf("note = %q, want the default %q", early.Note, createdByNote(runs[1].ID))
	}

	// Cut off: the run's context is cancelled under it (its claim was
	// lost, say). The files are saved and the sandbox closed. What a
	// shutdown and a killed process do to a run is in
	// resume_scenarios_test.go: saved on shutdown, resumed after either.
	w.assign("Interrupted", a.UserID)
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	before := len(w.llm.calls())
	w.llm.onCall = func(n int) {
		if n == before+2 {
			cancel() // after the write landed
		}
	}
	w.llm.script(callTool(toolWriteFile, map[string]any{"path": "keep/agent/cut.txt", "content": "saved anyway"}))
	w.sched.ProcessDueTasksForTenantForTest(ctx, w.tenant.ID)
	w.llm.onCall = nil
	runs = w.runs()
	if runs[2].Status != StatusFailed || !strings.Contains(runs[2].Error, "interrupted") {
		t.Fatalf("interrupted run = %s / %q", runs[2].Status, runs[2].Error)
	}
	if sut.Opened() != 2 || sut.Live() != 0 {
		t.Errorf("after a cancelled run: %d opened, %d live; want 2 and 0", sut.Opened(), sut.Live())
	}
	if w.kept()["agent:cut.txt"] != "saved anyway" {
		t.Errorf("an interrupted run's kept file must still be saved; got %v", keys(w.kept()))
	}
}

// ScenarioGateHalt: when a run stops on an approval card its kept files
// are saved and its sandbox closed. Approving the card resumes the run in
// a new sandbox loaded from the file store: kept files are back, scratch
// files are gone.
func ScenarioGateHalt(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Careful Poster", toolWriteFile, toolReadFile, toolBash, "post_to_channel")
	tk := w.assign("Draft, then announce", a.UserID)

	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/agent/draft.txt", "content": "Trivia is Thursday"}),
		callTool(toolWriteFile, map[string]any{"path": "tmp/scratch.txt", "content": "throwaway"}),
		callTool("post_to_channel", map[string]any{"channel": "C0PROMO", "text": "Trivia is Thursday"}),
	)
	w.runDue()
	run := w.onlyRun()
	cardsNow := w.pendingCards()
	if run.Status != StatusWaitingDecision || len(cardsNow) != 1 {
		t.Fatalf("setup: run = %s with %d cards, want waiting on one gate card", run.Status, len(cardsNow))
	}
	if sut.Opened() != 1 || sut.Live() != 0 {
		t.Fatalf("at a gate halt: %d opened, %d live; want the one sandbox closed", sut.Opened(), sut.Live())
	}
	if w.kept()["agent:draft.txt"] != "Trivia is Thursday" {
		t.Fatalf("kept files must be saved at a gate halt; got %v", w.kept())
	}
	if note := w.ownFile(a.UserID, "draft.txt").Note; note != "" {
		t.Errorf("note = %q at a halt; the default note waits for the run to end", note)
	}

	if _, err := cards.ServiceForGating().ResolveDecision(w.ctx, w.maya, cardsNow[0].ID, "approve", noDM{}); err != nil {
		t.Fatalf("approving the gate card: %v", err)
	}
	w.llm.script(
		callTool(toolReadFile, map[string]any{"path": "keep/agent/draft.txt"}),
		callTool(toolReadFile, map[string]any{"path": "tmp/scratch.txt"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Announced.", "outcome": OutcomeDone}),
	)
	w.runDue()

	calls := w.llm.calls()
	if len(calls) != 6 {
		t.Fatalf("model calls = %d, want 6", len(calls))
	}
	if got := lastToolResult(t, calls[4]); !strings.Contains(got, "Trivia is Thursday") {
		t.Errorf("the resumed run read %q, want the kept draft rehydrated from the file store", got)
	}
	if got := lastToolResult(t, calls[5]); !strings.Contains(got, "no such file") {
		t.Errorf("tmp/ must not survive a gate halt; reading it gave %q", got)
	}
	if got := w.onlyRun(); got.Status != StatusCompleted {
		t.Fatalf("run = %s (%q), want completed", got.Status, got.Error)
	}
	if sut.Opened() != 2 || sut.Live() != 0 {
		t.Errorf("after resuming: %d opened, %d live; want a second sandbox, closed", sut.Opened(), sut.Live())
	}
	// The file was never described, so it carries the default note and
	// the run's summary says so.
	if note := w.ownFile(a.UserID, "draft.txt").Note; note != createdByNote(run.ID) {
		t.Errorf("note = %q, want %q", note, createdByNote(run.ID))
	}
	if got := w.onlyRun(); !strings.Contains(got.Summary, "Kept without a note") || !strings.Contains(got.Summary, "keep/agent/draft.txt") {
		t.Errorf("the run summary should flag the file kept without a note, got %q", got.Summary)
	}
	if got, _ := w.taskNow(tk.ID); got.Status != "done" {
		t.Errorf("task = %s, want done", got.Status)
	}
}

// ScenarioNoRunner: with no runner online, the first workspace-tool call
// fails at once, the run fails and its task is blocked with the reason.
// The factory must hand back a sandbox whose Open returns ErrNoRunner.
func ScenarioNoRunner(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	if f != nil {
		w.start(f)
	}
	a := w.agent("Stranded Agent", toolBash, toolWriteFile)
	tk := w.assign("Crunch the numbers", a.UserID)
	w.llm.script(
		callTool(toolBash, map[string]any{"command": "echo should never run"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Pretended.", "outcome": OutcomeDone}),
	)
	w.runDue()

	run := w.onlyRun()
	if run.Status != StatusFailed || run.Error != "no sandbox runner online" {
		t.Fatalf("run = %s / %q, want failed with \"no sandbox runner online\"", run.Status, run.Error)
	}
	if n := len(w.llm.calls()); n != 1 {
		t.Errorf("model calls = %d, want 1: the run stops at the failed call", n)
	}
	got, events := w.taskNow(tk.ID)
	notes := commentsBy(events, a.UserID)
	if got.Status != "blocked" || got.BlockedReason != "No sandbox runner online" {
		t.Errorf("task = %s / %q, want blocked: No sandbox runner online", got.Status, got.BlockedReason)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "no sandbox runner is online") {
		t.Errorf("the task should say why, once; got %q", notes)
	}
	if len(w.kept()) != 0 {
		t.Errorf("nothing ran, yet files were kept: %v", w.kept())
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// subjectTask creates a marketing task assigned to an agent whose subject
// is the given person.
func (w *world) subjectTask(title string, agentID uuid.UUID, subject *services.Caller) *task.Task {
	w.t.Helper()
	// A task's subject is set only by a code trigger (OpenForAgent).
	res, err := task.Service().OpenForAgent(w.ctx, task.AgentTask{
		TenantID: w.tenant.ID, App: "test", AgentUserID: agentID, RoleName: roleMarketing,
		Title: title, DedupKey: "subject:" + uuid.NewString(), Subject: &subject.UserID,
	})
	if err != nil || res.Task == nil || res.Skipped != "" {
		w.t.Fatalf("creating subject task: %v (skipped: %q)", err, res.Skipped)
	}
	return res.Task
}

// ScenarioBashOutput: a command past its timeout is reported as killed,
// not as a failure of its own, and a flood of output is cut before it
// reaches the model.
func ScenarioBashOutput(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	sut := w.start(f)
	a := w.agent("Noisy Agent", toolBash)
	w.assign("Make noise", a.UserID)
	w.llm.script(
		callTool(toolBash, map[string]any{"command": "echo started; sleep 30", "timeout_seconds": 1}),
		callTool(toolBash, map[string]any{"command": "yes 0123456789 | head -c 300000; echo THE-END; exit 3"}),
		callTool(toolBash, map[string]any{"command": "echo oops >&2; exit 7"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Noise made.", "outcome": OutcomeDone}),
	)
	w.runDue()
	calls := w.llm.calls()
	if len(calls) != 4 || w.onlyRun().Status != StatusCompleted {
		t.Fatalf("model calls = %d, run = %s (%q)", len(calls), w.onlyRun().Status, w.onlyRun().Error)
	}
	if got := lastToolResult(t, calls[1]); !strings.HasPrefix(got, "KILLED") || !strings.Contains(got, "1 second timeout") {
		t.Errorf("a timed-out command should say it was killed, got %q", got)
	}
	flood := lastToolResult(t, calls[2])
	if len(flood) > execOutputMax+1000 || !strings.Contains(flood, "bytes cut") ||
		!strings.Contains(flood, "THE-END") || !strings.HasPrefix(flood, "exit code: 3") {
		t.Errorf("300 kB of output should be cut to its ends with the exit code; got %d bytes: %.80q...", len(flood), flood)
	}
	if got := lastToolResult(t, calls[3]); !strings.Contains(got, "exit code: 7") || !strings.Contains(got, "stderr:\noops") {
		t.Errorf("a failing command should show its exit code and stderr, got %q", got)
	}
	if sut.Opened() != 1 || sut.Live() != 0 {
		t.Errorf("%d opened, %d live; a timeout must not cost the run its sandbox", sut.Opened(), sut.Live())
	}
}
