package agents

// The wrapper every workspace tool call goes through: find the run's
// workspace, get its sandbox (opening one if need be), run the tool, and
// deal with what can go wrong around it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/tools"
)

// How long a tool call waits for a slot when every runner is full, and
// how often it looks. Variables so tests need not wait.
var (
	busyWait = 20 * time.Second
	busyPoll = 2 * time.Second
)

func workspaceHandler(name string, svc *AgentService) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (out string, err error) {
		args := toolArgs{}
		if len(input) > 0 {
			if err := json.Unmarshal(input, &args); err != nil {
				return "", fmt.Errorf("parsing input: %w", err)
			}
		}
		w, err := svc.workspaceFor(ec)
		if err != nil {
			return "", err
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		// A Sandbox is an interface with a network and another machine
		// behind it. A panic in one must cost this tool call, not the
		// process and every other run in it.
		defer func() {
			if r := recover(); r != nil {
				slog.Error("workspace tool panicked", "tool", name, "run_id", w.run.ID, "panic", r, "stack", string(debug.Stack()))
				svc.work.dropAfterPanic(ec.Ctx, w)
				out, err = "", errors.New("the sandbox failed unexpectedly and was closed; nothing from this call can be relied on. "+
					"Your next call opens a fresh sandbox with your kept files as they were last saved")
			}
		}()
		sess, err := svc.openSession(ec.Ctx, w)
		if err != nil {
			return "", err
		}
		w.cmdFailed = false
		out, err = svc.runWorkspaceTool(ec.Ctx, w, sess, name, args)
		if w.cmdFailed {
			ec.MarkFailed()
		}
		return out, err
	}
}

// dropAfterPanic lets go of a session whose implementation panicked.
// Closing it may panic too.
func (ws *workspaces) dropAfterPanic(ctx context.Context, w *workspace) {
	defer func() {
		if r := recover(); r != nil {
			w.sess, w.layout, w.base = nil, nil, nil
		}
	}()
	ws.lose(ctx, w)
}

// openSession returns the run's sandbox, opening it if this is the first
// call. No runner online blocks the task: nothing will change until a
// person brings one back. Runners online but full is different, and
// passes on its own: wait a little, then tell the model to try again.
func (s *AgentService) openSession(ctx context.Context, w *workspace) (SandboxSession, error) {
	sess, err := s.work.session(ctx, w)
	for deadline := time.Now().Add(busyWait); errors.Is(err, ErrRunnersBusy) && time.Now().Before(deadline); {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(busyPoll):
		}
		sess, err = s.work.session(ctx, w)
	}
	switch {
	case errors.Is(err, ErrRunnersBusy):
		return nil, errors.New("every sandbox runner is busy with other runs right now, so nothing was run. " +
			"This passes on its own: make the same call again. If it keeps happening, finish with outcome blocked and say the runners were full")
	case errors.Is(err, ErrNoRunner):
		s.blockNoRunner(ctx, w)
		return nil, errors.New(ErrNoRunner.Error() + ": this task has been blocked until one is back. Nothing was run")
	}
	return sess, err
}

func (s *AgentService) runWorkspaceTool(ctx context.Context, w *workspace, sess SandboxSession, name string, args toolArgs) (string, error) {
	out, err := callWorkspaceTool(ctx, w, sess, name, args)
	if errors.Is(err, ErrSandboxLost) {
		s.work.lose(ctx, w)
		return "", errors.New("the sandbox was lost (its runner disconnected). Files in tmp/ and unsaved changes under keep/ are gone. " +
			"Your next call opens a fresh sandbox with your kept files as they were last saved")
	}
	if err != nil {
		return "", err
	}
	if w.notice != "" {
		out, w.notice = out+"\n\n"+w.notice, ""
	}
	switch {
	case w.diskFull:
		out += "\n\n" + s.work.replaceFullSandbox(ctx, w)
	case name == toolBash:
		out += s.work.keepCountWarning(ctx, w, sess)
	}
	return out, nil
}

// replaceFullSandbox deals with a sandbox that went over its disk
// limits. The runner runs nothing more in it, not even an rm, so it is
// no use to the agent: save what is under keep/, close it, and let the
// next call open a fresh one. The caller holds w.mu.
func (ws *workspaces) replaceFullSandbox(ctx context.Context, w *workspace) string {
	w.diskFull = false
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	rep := ws.syncBack(dctx, w)
	ws.report(dctx, w, rep)
	ws.closeSession(dctx, w)
	return "The sandbox went over its disk limits and was closed: nothing more could run in it. " +
		"Files under keep/ were saved first, within the usual limits (" + strconv.Itoa(len(rep.saved)) + " saved); everything in tmp/ is gone. " +
		"Your next call opens a fresh sandbox with your kept files. Write less to disk this time."
}

// keepCountWarning tells the model, once, that keep/ now holds more
// files than a run will look at when it saves, while it can still do
// something about it.
func (ws *workspaces) keepCountWarning(ctx context.Context, w *workspace, sess SandboxSession) string {
	if w.keepWarned {
		return ""
	}
	res, err := sess.Exec(ctx, "find ../keep -type f | head -n "+strconv.Itoa(keepListMax+1)+" | wc -l", 30*time.Second)
	if err != nil || res.ExitCode != 0 {
		return ""
	}
	n, err := strconv.Atoi(strings.TrimSpace(res.Stdout))
	if err != nil || n <= keepListMax {
		return ""
	}
	w.keepWarned = true
	return fmt.Sprintf("\n\nWARNING: keep/ now holds more than %d files. Only the first %d (shallowest folders first) are looked at when the run saves; "+
		"the rest will NOT be kept. Move bulky things (a virtualenv, a cache, unpacked archives) to tmp/, or pack them into one file.", keepListMax, keepListMax)
}
