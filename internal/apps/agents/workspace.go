package agents

// An agent run's workspace: one sandbox session per run, opened on the
// first workspace-tool call and closed when the stretch ends, with the
// run's visible kept files loaded in (docs/agent-sandbox.md, sections 1
// and 3). Code only ever runs through the Sandbox interface; there is no
// fallback to Kit's own machine.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/services"
)

const (
	// workspaceTTL is the longest one sandbox session may live. A stretch
	// of a run is far shorter; this is the backstop if Kit dies mid-run.
	workspaceTTL = time.Hour
	// closeTimeout bounds saving kept files and closing the session when a
	// stretch ends, on a context detached from the run's.
	closeTimeout = 3 * time.Minute
	// hydrateMaxBytes and hydrateMaxFiles bound what is copied into a new
	// session. Files past the budget stay in the file store and are named
	// to the agent, which can still read them with get_kept_file.
	hydrateMaxBytes = 200 << 20
	hydrateMaxFiles = 1000
)

// workspaces holds the live workspace of every run this process is
// executing. A run's entry exists from the start of a stretch to its end,
// whether or not a sandbox was ever opened for it.
type workspaces struct {
	pool  *pgxpool.Pool
	files *services.FileService

	mu      sync.Mutex
	sandbox Sandbox
	byRun   map[uuid.UUID]*workspace
	// runNotes is what sync-back has to say about runs with no task,
	// held until each has ended (syncback_report.go).
	runNotes map[uuid.UUID]string
}

func newWorkspaces(pool *pgxpool.Pool) *workspaces {
	return &workspaces{pool: pool, files: services.NewFileService(pool), byRun: map[uuid.UUID]*workspace{}}
}

// SetSandbox wires the Sandbox that agent runs open their workspaces on:
// sandbox.Default() in production, the fake in tests. With none set, a
// workspace tool fails exactly as it does with no runner online.
func SetSandbox(sb Sandbox) {
	if instance == nil || instance.svc == nil {
		return
	}
	w := instance.svc.work
	w.mu.Lock()
	w.sandbox = sb
	w.mu.Unlock()
}

// workspace is one run's sandbox for one stretch.
type workspace struct {
	run   *Run
	actor services.FileActor
	// stop ends the stretch: it cancels the context the agent loop runs on.
	stop context.CancelFunc

	// mu serializes tool calls: one command at a time per sandbox.
	mu       sync.Mutex
	sess     SandboxSession
	openedAt time.Time
	layout   *layout
	// base is what the file store held when each kept file was loaded,
	// by workspace path. Sync-back saves only what differs from it.
	base map[string]baseFile
	// told is what sync-back has already reported, so a second pass
	// (finish, then the end of the stretch) doesn't say it twice.
	told map[string]bool
	// notice is told to the model once, on its next tool result.
	notice string
	// diskFull is set by a command the sandbox stopped for disk: the
	// session takes no more work and is replaced after this call.
	diskFull bool
	// cmdFailed is set by a bash call whose command did not succeed,
	// for the handler to mark the tool call failed (tools.MarkFailed).
	cmdFailed bool
	// keepWarned is set once the model has been told keep/ holds more
	// files than a run saves.
	keepWarned bool
	ended      bool
}

// baseFile is the version of a kept file a workspace started from.
type baseFile struct {
	versionID *uuid.UUID
	sha256    string
}

// begin registers a run's workspace for one stretch and returns the
// context the agent loop must run on, plus the function that ends it:
// kept files are saved, the sandbox is closed and its time recorded. end
// is safe to call more than once; halted says the stretch stopped on an
// approval card, so the run is not over.
func (ws *workspaces) begin(ctx context.Context, run *Run, caller *services.Caller) (context.Context, func(halted bool)) {
	runCtx, cancel := context.WithCancel(ctx)
	w := &workspace{
		run:   run,
		actor: services.FileActor{Caller: caller, SubjectUserID: run.OnBehalfOf, RunID: &run.ID},
		stop:  cancel,
		told:  map[string]bool{},
	}
	ws.mu.Lock()
	ws.byRun[run.ID] = w
	ws.mu.Unlock()

	var once sync.Once
	return runCtx, func(halted bool) {
		once.Do(func() {
			defer cancel()
			ws.mu.Lock()
			delete(ws.byRun, run.ID)
			ws.mu.Unlock()
			// Detached: a run whose context was cancelled still saves
			// its files and gives the runner its slot back, as long as
			// this process lives to do it. That is not a promise about
			// deploys: on shutdown Kit waits for its HTTP server, not for
			// agent runs, so a run cut off by a restart may lose what it
			// had not saved. Surviving that is phase R3 (grace period
			// and resume); until then the runner's own TTL frees the
			// slot.
			dctx, done := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
			defer done()
			ws.finish(dctx, w, halted)
		})
	}
}

// get returns the live workspace of a run, or nil.
func (ws *workspaces) get(runID uuid.UUID) *workspace {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.byRun[runID]
}

// finish saves kept files and closes the sandbox, if one was opened.
func (ws *workspaces) finish(ctx context.Context, w *workspace, halted bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ended = true
	if w.sess == nil {
		return
	}
	rep := ws.syncBack(ctx, w)
	if !halted {
		// The run is over: a file it made and never described still gets
		// a note saying where it came from.
		if _, err := ws.files.NoteNewFiles(ctx, w.actor, createdByNote(w.run.ID)); err != nil {
			slog.Error("noting new kept files", "run_id", w.run.ID, "error", err)
		}
	}
	ws.report(ctx, w, rep)
	ws.closeSession(ctx, w)
}

// closeSession destroys the sandbox and adds the time it was held to the
// run. The caller holds w.mu.
func (ws *workspaces) closeSession(ctx context.Context, w *workspace) {
	sess := w.sess
	if sess == nil {
		return
	}
	w.sess, w.layout, w.base = nil, nil, nil
	if err := sess.Close(ctx); err != nil {
		slog.Error("closing sandbox session", "run_id", w.run.ID, "session", sess.ID(), "error", err)
	}
	held := time.Since(w.openedAt).Milliseconds()
	_, err := ws.pool.Exec(ctx, `
		UPDATE agent_runs SET sandbox_ms = sandbox_ms + $3 WHERE tenant_id = $1 AND id = $2`,
		w.run.TenantID, w.run.ID, held)
	if err != nil {
		slog.Error("recording sandbox time", "run_id", w.run.ID, "error", err)
	}
}

// errWorkspaceOver is returned to a tool call that arrives after its
// stretch ended.
var errWorkspaceOver = errors.New("this run's sandbox has been closed")

// session returns the run's sandbox session, opening and loading it on
// the first call. The caller holds w.mu.
func (ws *workspaces) session(ctx context.Context, w *workspace) (SandboxSession, error) {
	if w.ended {
		return nil, errWorkspaceOver
	}
	if w.sess != nil {
		return w.sess, nil
	}
	ws.mu.Lock()
	sb := ws.sandbox
	ws.mu.Unlock()
	if sb == nil {
		return nil, ErrNoRunner
	}
	sess, err := sb.Open(ctx, SandboxOpenRequest{TenantID: w.run.TenantID, RunID: w.run.ID, TTL: workspaceTTL})
	if err != nil {
		return nil, err
	}
	w.sess, w.openedAt = sess, time.Now()
	if err := ws.hydrate(ctx, w); err != nil {
		// A half-loaded workspace would be synced back as if the agent
		// had deleted or never seen the rest: throw it away instead.
		ws.closeSession(context.WithoutCancel(ctx), w)
		return nil, fmt.Errorf("loading kept files into the sandbox: %w", err)
	}
	return sess, nil
}

// lose drops a session whose workspace is gone (its runner disconnected).
// Nothing can be saved from it; the next tool call opens a fresh one. The
// caller holds w.mu.
func (ws *workspaces) lose(ctx context.Context, w *workspace) {
	slog.Warn("sandbox session lost mid-run", "run_id", w.run.ID, "tenant_id", w.run.TenantID)
	ws.closeSession(context.WithoutCancel(ctx), w)
}

// SandboxTime returns how long a run has held a sandbox open, across all
// its stretches.
func (s *AgentService) SandboxTime(ctx context.Context, tenantID, runID uuid.UUID) time.Duration {
	var ms int64
	err := s.pool.QueryRow(ctx,
		`SELECT sandbox_ms FROM agent_runs WHERE tenant_id = $1 AND id = $2`, tenantID, runID).Scan(&ms)
	if err != nil {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// sandboxNote is the line get_agent_run adds for a run that used a
// sandbox; empty for one that did not.
func (s *AgentService) sandboxNote(ctx context.Context, r *Run) string {
	d := s.SandboxTime(ctx, r.TenantID, r.ID)
	if d <= 0 {
		return ""
	}
	return fmt.Sprintf("\n\nSandbox time: %s", d.Round(100*time.Millisecond))
}

// createdByNote is the note a kept file gets when the run that made it
// gave none.
func createdByNote(runID uuid.UUID) string {
	return "created by run " + services.ShortID(runID.String())
}

// blockNoRunner ends a run that asked for a sandbox when none could be
// had: the run fails, its task is blocked with a comment saying why, and
// the stretch is stopped. Nothing is retried and nothing runs elsewhere.
func (s *AgentService) blockNoRunner(ctx context.Context, w *workspace) {
	dctx, cancel := detached(ctx)
	defer cancel()
	why := ErrNoRunner.Error()
	note := fmt.Sprintf("%s could not finish this task: no sandbox runner is online, so it has nowhere to run code. "+
		"Once a runner is back (Runners in the console), comment here or reassign the task to try again.",
		s.agentName(dctx, w.run))
	if _, err := s.endWithNote(dctx, w.run, StatusFailed, "", why, note, "No sandbox runner online"); err != nil {
		slog.Error("blocking run with no sandbox runner", "run_id", w.run.ID, "error", err)
	}
	w.stop()
}

// beginWork is workspaces.begin for the run path: it builds the caller
// the run's files are read and written as. If that fails the run still
// goes ahead; its workspace tools then report that they can't be used.
func (s *AgentService) beginWork(ctx context.Context, run *Run) (context.Context, func(halted bool)) {
	c, err := s.agentCaller(ctx, run.TenantID, run.AgentUserID)
	if err != nil {
		slog.Error("preparing run workspace", "run_id", run.ID, "error", err)
		return ctx, func(bool) {}
	}
	return s.work.begin(ctx, run, c)
}
