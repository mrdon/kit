package agents

// Resuming a run another Kit process left 'running'
// (docs/agent-sandbox.md, section 2): one that a shutdown saved and
// handed off, or one that died with its Kit process and was handed back
// by the scheduler's stuck-row recovery.
//
// A run is resumed only when that cannot repeat anything outside its
// sandbox. Kit records a model turn before running its tool calls and
// their results only after the whole batch, so a run cut off in between
// has calls whose outcome is unknown. If every one of them is a sandbox
// tool, the run carries on: a command is never run twice (the sandbox's
// outbox), and the model is told what it had called. If any of them is
// anything else (a message, a task change, an approval card) the run is
// not resumed: its kept files are saved and it ends as interrupted, as it
// did before R3.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// recovery is what a resumed stretch knows about how the last one ended.
type recovery struct {
	// calls are the tool calls of the last recorded turn that have no
	// recorded results.
	calls []anthropic.Content
	// sandbox is "same", "fresh" or "none"; outcome is what became of
	// the command that was in flight.
	sandbox string
	outcome *SandboxInterrupted
}

// resumableTools are the tools whose unrecorded calls a resumed run can
// live with: they act only inside the run's own sandbox.
var resumableTools = map[string]bool{
	toolBash: true, toolReadFile: true, toolWriteFile: true, toolEditFile: true, toolGlob: true,
	// A subagent has no effect outside the sandbox either; it is not carried on
	// but run again from the start (see user_agent_recovered.tmpl).
	toolRunSubagent: true,
}

// resumeOrEnd decides what becomes of a run claimed while 'running'. stop
// is true when the run is not to be carried on by this stretch.
func (a *AgentsApp) resumeOrEnd(ctx context.Context, rc *runCtx) (stop bool, err error) {
	ctx = markInfra(ctx) // any end decided here is a recovery, not the work's fault
	ws := a.svc.work
	rec, err := ws.loadRecord(ctx, rc.tenant.ID, rc.run.ID)
	if err != nil {
		return a.endUnresumable(ctx, rc, "its workspace record could not be read", err)
	}
	handedOff := rec != nil && rec.HandedOffAt != nil
	if !handedOff && rc.job.RecoveredAt == nil && rc.job.ClaimToken != nil {
		// Claimed while already running, and neither handed off by a
		// shutdown nor handed back by the scheduler's stuck-row
		// recovery: the last claim was never found abandoned, so a
		// stretch may still be working this run. It is that stretch's
		// to finish and report (it will be told its claim is gone at
		// its next heartbeat); failing the run here as "interrupted"
		// would end work that is going fine.
		slog.Warn("agent run claimed while a stretch may still be running it; leaving it alone",
			"run_id", rc.run.ID, "job_id", rc.job.ID)
		rc.parked = true // not ours to report on
		return true, nil
	}
	if rec == nil || rc.run.SessionID == nil {
		// It never had a sandbox: what it had done is in the session,
		// and picking up mid-turn isn't safe.
		return true, a.failRun(ctx, rc, interruptedText)
	}
	calls, err := a.unrecordedCalls(ctx, rc)
	if err != nil {
		return a.endUnresumable(ctx, rc, "its last turn could not be read", err)
	}
	for _, c := range calls {
		if !resumableTools[c.Name] {
			slog.Info("agent run not resumed: a call outside the sandbox has no recorded result",
				"run_id", rc.run.ID, "tool", c.Name)
			a.svc.salvage(ctx, rc.run)
			return true, a.failRun(ctx, rc, interruptedText)
		}
	}
	if handedOff {
		// Claimed here, so that the mark resumes the run once.
		if ok, err := ws.claimHandOff(ctx, rc.tenant.ID, rc.run.ID); err != nil || !ok {
			rc.parked = true
			return true, err
		}
	}
	rc.recovery = &recovery{calls: calls}
	return false, nil
}

// endUnresumable ends a run that cannot be resumed because something it
// needs is unreadable. Returning the error instead would leave the run
// 'running': the scheduler only logs it, recovers the run, and it fails
// the same way every cycle while its kept files are never saved.
func (a *AgentsApp) endUnresumable(ctx context.Context, rc *runCtx, why string, cause error) (bool, error) {
	slog.Error("agent run not resumed: "+why, "run_id", rc.run.ID, "error", cause)
	if rc.run.SessionID != nil {
		a.svc.salvage(ctx, rc.run)
	}
	return true, a.failRun(ctx, rc, interruptedText+"; it was not resumed because "+why)
}

// unrecordedCalls returns the tool calls of the session's last model
// turn if no results were recorded after it.
func (a *AgentsApp) unrecordedCalls(ctx context.Context, rc *runCtx) ([]anthropic.Content, error) {
	events, err := models.GetSessionEvents(ctx, a.pool, rc.tenant.ID, *rc.run.SessionID)
	if err != nil {
		return nil, fmt.Errorf("loading session to resume: %w", err)
	}
	var calls []anthropic.Content
	for i := range events {
		switch events[i].EventType { //nolint:exhaustive // only the events that open or close a turn's calls
		case models.EventTypeAssistantTurn:
			var data struct {
				Content []anthropic.Content `json:"content"`
			}
			calls = nil
			if err := json.Unmarshal(events[i].Data, &data); err != nil {
				// Unreadable: what it called is unknown, so not resumable.
				return nil, fmt.Errorf("reading the run's last turn: %w", err)
			}
			for _, c := range data.Content {
				if c.Type == "tool_use" {
					calls = append(calls, c)
				}
			}
		case models.EventTypeToolResults:
			calls = nil
		}
	}
	return calls, nil
}

// resumeSession continues the session of a run being recovered.
func (a *AgentsApp) resumeSession(ctx context.Context, rc *runCtx) error {
	s, err := models.GetSession(ctx, a.pool, rc.tenant.ID, *rc.run.SessionID)
	if err != nil || s == nil {
		return fmt.Errorf("loading session to resume: %w", errors.Join(err, services.ErrNotFound))
	}
	rc.session, rc.resumed = s, true
	return nil
}

// reattach gives a resumed stretch the sandbox its run had, if it still
// exists, with the base versions that sandbox was loaded from. Otherwise
// the workspace stays closed and the next sandbox call opens a fresh one
// from the kept files as last saved. Nothing of the old sandbox, or of
// its record, is carried into the fresh one.
func (ws *workspaces) reattach(ctx context.Context, w *workspace, rc *recovery) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rc.sandbox = "fresh"
	rec, err := ws.loadRecord(ctx, w.run.TenantID, w.run.ID)
	if err != nil || rec == nil {
		return
	}
	sess, outcome := ws.reattachSession(ctx, w, rec)
	if sess == nil {
		ws.dropRecord(ctx, w.run.TenantID, w.run.ID)
		return
	}
	l, err := ws.buildLayout(ctx, w.actor)
	if err != nil {
		logErr("resuming workspace", w.run.ID, err)
		_ = sess.Close(context.WithoutCancel(ctx))
		ws.dropRecord(ctx, w.run.TenantID, w.run.ID)
		return
	}
	w.sess, w.openedAt, w.layout, w.base = sess, rec.OpenedAt, l, rec.Base
	rc.sandbox, rc.outcome = "same", outcome
}

// reattachSession asks the Sandbox for the run's session. It returns nil
// unless the session is the very one the record names.
func (ws *workspaces) reattachSession(ctx context.Context, w *workspace, rec *workspaceRecord) (SandboxSession, *SandboxInterrupted) {
	ws.mu.Lock()
	sb, draining := ws.sandbox, ws.draining
	ws.mu.Unlock()
	res, ok := sb.(SandboxResumer)
	if !ok || draining {
		return nil, nil
	}
	sess, outcome, err := res.Reattach(ctx, SandboxOpenRequest{TenantID: w.run.TenantID, RunID: w.run.ID, TTL: workspaceTTL})
	if err != nil {
		// Owned by a Kit process that is still alive, or unreachable:
		// that sandbox is not this stretch's to use.
		slog.Warn("resuming run: its sandbox could not be re-attached", "run_id", w.run.ID, "error", err)
		return nil, nil
	}
	if sess == nil {
		return nil, nil
	}
	if sess.ID() != rec.SessionID {
		slog.Error("resuming run: re-attached a session the run's record does not name; closing it",
			"run_id", w.run.ID, "session", sess.ID())
		_ = sess.Close(context.WithoutCancel(ctx))
		return nil, nil
	}
	return sess, outcome
}

// salvage saves the kept files of a run that is not being resumed, from
// the sandbox it left behind, through sync-back, and closes the sandbox.
func (s *AgentService) salvage(ctx context.Context, run *Run) {
	c, err := s.agentCaller(ctx, run.TenantID, run.AgentUserID)
	if err != nil {
		logErr("salvaging workspace", run.ID, err)
		return
	}
	ws := s.work
	w := &workspace{
		run:   run,
		actor: services.FileActor{Caller: c, SubjectUserID: run.OnBehalfOf, RunID: &run.ID},
		stop:  func() {},
		told:  map[string]bool{},
		done:  make(chan struct{}),
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	ws.reattach(dctx, w, &recovery{})
	ws.finish(dctx, w, false)
}

// recoveredText is the message a resumed stretch starts with.
func recoveredText(rc *recovery) string {
	var calls []string
	subagent := false
	for _, c := range rc.calls {
		subagent = subagent || c.Name == toolRunSubagent
		input, _ := json.Marshal(c.Input)
		calls = append(calls, "- "+c.Name+" "+promptQuote(string(input), 400))
	}
	return mustRender("user_agent_recovered.tmpl", map[string]any{
		"Calls":    strings.Join(calls, "\n"),
		"Subagent": subagent,
		"Outcome":  outcomeText(rc.outcome),
		"Sandbox":  rc.sandbox,
	})
}

func outcomeText(o *SandboxInterrupted) string {
	switch {
	case o == nil:
		return ""
	case o.NotRun:
		return "It never reached the sandbox: it did not run."
	case o.ResultLost:
		return "It ran, but its output was lost in the restart."
	case o.Result == nil:
		return ""
	}
	r := o.Result
	var b strings.Builder
	fmt.Fprintf(&b, "It ran to its end with exit code %d", r.ExitCode)
	switch {
	case r.TimedOut:
		b.WriteString(" (it hit its time limit)")
	case r.Killed != "":
		b.WriteString(" (it was stopped: " + r.Killed + ")")
	}
	b.WriteString(".")
	if out := strings.TrimSpace(r.Stdout); out != "" {
		b.WriteString("\nstdout: " + promptQuote(out, 4000))
	}
	if out := strings.TrimSpace(r.Stderr); out != "" {
		b.WriteString("\nstderr: " + promptQuote(out, 2000))
	}
	return b.String()
}
