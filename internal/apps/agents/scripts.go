package agents

// Library scripts in the agents app (docs/agent-sandbox.md, section 5):
// the adapter that lets services.ScriptService open sandbox sessions
// through this package's Sandbox seam, the hook that runs a script in
// the calling run's own sandbox, and the approved scripts laid out
// read-only under /workspace/scripts/ with a short list in the prompt.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/scripts"
	"github.com/mrdon/kit/internal/services"
)

// ScriptSandbox adapts a Sandbox to what library scripts run on outside
// an agent run: one fresh session per run, with no agent run behind it.
// Its errors keep the seam's identity (ErrNoRunner, ErrRunnersBusy) and
// also match the scripts package's names for them.
func ScriptSandbox(sb Sandbox) scripts.Sandbox { return scriptSandbox{sb} }

type scriptSandbox struct{ sb Sandbox }

func (s scriptSandbox) Open(ctx context.Context, tenantID uuid.UUID, ttl time.Duration) (scripts.Session, func(context.Context) error, error) {
	if s.sb == nil {
		return nil, nil, fmt.Errorf("%w: %w", scripts.ErrNoRunner, ErrNoRunner)
	}
	sess, err := s.sb.Open(ctx, SandboxOpenRequest{TenantID: tenantID, RunID: uuid.Nil, TTL: ttl})
	switch {
	case errors.Is(err, ErrNoRunner):
		return nil, nil, fmt.Errorf("%w: %w", scripts.ErrNoRunner, err)
	case errors.Is(err, ErrRunnersBusy):
		return nil, nil, fmt.Errorf("%w: %w", scripts.ErrRunnersBusy, err)
	case err != nil:
		return nil, nil, err
	}
	return &scriptSession{sess: sess}, sess.Close, nil
}

// scriptSession is a SandboxSession seen as a scripts.Session.
type scriptSession struct {
	sess SandboxSession
	// diskFull is set when the sandbox stopped a command for disk.
	diskFull bool
}

func (s *scriptSession) Exec(ctx context.Context, cmd string, timeout time.Duration) (scripts.ExecResult, error) {
	r, err := s.sess.Exec(ctx, cmd, timeout)
	if r.Killed == SandboxKilledDisk {
		s.diskFull = true
	}
	return scripts.ExecResult{ExitCode: r.ExitCode, Stdout: r.Stdout, Stderr: r.Stderr, TimedOut: r.TimedOut, Killed: r.Killed}, err
}

func (s *scriptSession) ReadFile(ctx context.Context, path string) ([]byte, error) {
	return s.sess.ReadFile(ctx, path)
}

func (s *scriptSession) WriteFile(ctx context.Context, path string, data []byte) error {
	return s.sess.WriteFile(ctx, path, data)
}

// ScriptRunHost returns the hook services.ScriptService uses to run a
// script inside the calling agent run's sandbox. Empty until the agents
// app is configured.
func ScriptRunHost() services.ScriptRunHost {
	return func(ctx context.Context, c *services.Caller, jobID *uuid.UUID, fn func(scripts.Session) error) (bool, error) {
		if instance == nil || instance.svc == nil {
			return false, nil
		}
		return instance.svc.runScriptInRun(ctx, c, jobID, fn)
	}
}

// runScriptInRun runs fn in the sandbox of the run a named agent's tool
// call belongs to, one command at a time with the run's other tools.
// inRun is false for any caller that is not that run's agent.
func (s *AgentService) runScriptInRun(ctx context.Context, c *services.Caller, jobID *uuid.UUID, fn func(scripts.Session) error) (bool, error) {
	if c == nil || !c.AgentUser || jobID == nil {
		return false, nil
	}
	run, err := getRunByJob(ctx, s.pool, c.TenantID, *jobID)
	if err != nil || run == nil || run.AgentUserID != c.UserID {
		return false, err
	}
	w := s.work.get(run.ID)
	if w == nil {
		return false, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	sess, err := s.openSession(ctx, w)
	if err != nil {
		return true, err
	}
	adapted := &scriptSession{sess: sess}
	err = fn(adapted)
	switch {
	case errors.Is(err, ErrSandboxLost):
		s.work.lose(ctx, w)
		return true, errors.New("the sandbox was lost (its runner disconnected) while the script ran. " +
			"Your next call opens a fresh sandbox with your kept files as they were last saved")
	case adapted.diskFull:
		s.work.replaceFullSandbox(ctx, w)
	}
	return true, err
}

// scriptPath is where an approved script sits in a run's workspace,
// relative to /workspace. The second result is false for a script the
// layout has no folder for.
func scriptPath(l *layout, sc services.RunnableScript) (string, bool) {
	switch sc.Scope.Kind {
	case scripts.ScopeBuiltin:
		return dirScripts + "/builtin/" + sc.Name, true
	case scripts.ScopeTenant:
		return dirScripts + "/tenant/" + sc.Name, true
	case scripts.ScopeAgent:
		return dirScripts + "/agent/" + sc.Name, true
	case scripts.ScopeRole:
		for _, dir := range l.roleDirs() {
			if l.roles[dir].ID == sc.Scope.ID {
				return dirScripts + "/role/" + dir + "/" + sc.Name, true
			}
		}
	}
	return "", false
}

// hydrateScriptsMax caps how many scripts are copied into a sandbox.
// The rest still run with run_script.
const hydrateScriptsMax = 200

func (ws *workspaces) scriptSvc() *services.ScriptService {
	return services.NewScriptService(ws.pool, ws.files)
}

// hydrateScripts copies the approved scripts the run can see under
// scripts/: <name>.py is the source, <name>.json what it declares. They
// are for reading. run_script never executes these copies: it writes
// the approved bytes afresh for each run. One that cannot be written is
// skipped; it never stops the session.
func (ws *workspaces) hydrateScripts(ctx context.Context, w *workspace, l *layout) error {
	list, err := ws.scriptSvc().ApprovedForRun(ctx, w.actor.Caller)
	if err != nil {
		slog.Warn("library scripts not loaded into sandbox", "run_id", w.run.ID, "error", err)
		return nil
	}
	for i, sc := range list {
		p, ok := scriptPath(l, sc)
		if !ok || i >= hydrateScriptsMax {
			continue
		}
		decl, _ := json.MarshalIndent(map[string]any{
			"name": sc.Name, "description": sc.Spec.Description, "input_schema": sc.Spec.InputSchema,
			"output_schema": sc.Spec.OutputSchema, "inputs": sc.Spec.Inputs, "outputs": sc.Spec.Outputs,
			"timeout_seconds": int(sc.Spec.Timeout().Seconds()),
		}, "", "  ")
		for path, data := range map[string][]byte{p + ".py": []byte(sc.Source), p + ".json": decl} {
			if err := w.sess.WriteFile(ctx, path, data); err != nil {
				if errors.Is(err, ErrSandboxLost) || ctx.Err() != nil {
					return err
				}
				slog.Warn("library script not loaded into sandbox", "run_id", w.run.ID, "path", path, "error", err)
			}
		}
	}
	return nil
}

// scriptsPromptMax caps the list of scripts in a run's prompt.
const scriptsPromptMax = 50

// scriptsPromptData is what system_agent_run.tmpl is given about library
// scripts.
type scriptsPromptData struct {
	Show bool
	// Workspace is true when the agent has a sandbox to read them in.
	Workspace bool
	// CanSave is true when the agent holds save_script.
	CanSave bool
	Index   string
}

// scriptsPrompt builds the library-scripts part of a run's system
// prompt: names and one-line descriptions of the approved scripts the
// run can see. Never the source or the schema; the agent reads those
// when it needs them.
//
// A description is its author's words on their way into a system prompt.
// Each is quoted, cut short and kept to one line here, and the template
// presents the list as data. Names are slugs and folder names are made
// safe by the layout, so neither can carry text.
func (s *AgentService) scriptsPrompt(ctx context.Context, run *Run) scriptsPromptData {
	granted, err := listGrantedTools(ctx, s.pool, run.TenantID, run.AgentUserID)
	if err != nil {
		return scriptsPromptData{}
	}
	d := scriptsPromptData{
		Workspace: slices.ContainsFunc(granted, isWorkspaceTool),
		CanSave:   slices.Contains(granted, "save_script"),
	}
	if !slices.Contains(granted, "run_script") && !slices.Contains(granted, "list_scripts") {
		return scriptsPromptData{}
	}
	actor, l, err := s.work.actorAndLayout(ctx, s, run)
	if err != nil {
		slog.Error("run prompt: script layout", "run_id", run.ID, "error", err)
		return scriptsPromptData{}
	}
	list, err := s.work.scriptSvc().ApprovedForRun(ctx, actor.Caller)
	if err != nil {
		slog.Error("run prompt: listing scripts", "run_id", run.ID, "error", err)
		return scriptsPromptData{}
	}
	var lines []string
	for _, sc := range list {
		p, ok := scriptPath(l, sc)
		if !ok {
			continue
		}
		if len(lines) == scriptsPromptMax {
			lines = append(lines, fmt.Sprintf("(%d more not shown: list_scripts lists them all)", len(list)-scriptsPromptMax))
			break
		}
		ref := "scope builtin"
		if sc.ID != uuid.Nil {
			ref = "script_id " + sc.ID.String()
		}
		lines = append(lines, fmt.Sprintf("- %s.py (%s): %s", p, ref, promptQuote(scripts.OneLine(sc.Spec.Description, scripts.MaxDescriptionRunes), scripts.MaxDescriptionRunes)))
	}
	d.Show, d.Index = len(lines) > 0, strings.Join(lines, "\n")
	return d
}
