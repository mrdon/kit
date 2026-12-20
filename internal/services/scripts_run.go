package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/scripts"
)

// ErrScriptArgs is returned for arguments a script will not take:
// against its schema, too large, or naming an input the caller cannot
// read. Nothing has run.
var ErrScriptArgs = errors.New("arguments refused")

func argsErrf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrScriptArgs, fmt.Sprintf(format, args...))
}

// inputFetcher loads one declared input with the actor's permissions.
// arg is the value of the argument the input is loaded from.
//
// This is the extension point for new data sources: register a fetcher
// under a new scripts.Input.Source in NewScriptService. A fetcher runs
// in Kit, before the sandbox starts, as the caller; the sandbox itself
// never calls Kit.
type inputFetcher func(ctx context.Context, a FileActor, in scripts.Input, arg any) ([]byte, error)

// fetchKeptFile loads a kept file the actor can read. The argument is
// the file's id, or an object naming it the way the kept-file tools do
// (scope, role, agent, user, path).
func (s *ScriptService) fetchKeptFile(ctx context.Context, a FileActor, in scripts.Input, arg any) ([]byte, error) {
	var ref FileRef
	switch v := arg.(type) {
	case string:
		ref.FileID = strings.TrimSpace(v)
	case map[string]any:
		ref = FileRef{
			FileID: argStr(v, "file_id"), Scope: argStr(v, "scope"), Agent: argStr(v, "agent"),
			User: argStr(v, "user"), Role: argStr(v, "role"), Path: argStr(v, "path"),
		}
	default:
		return nil, argsErrf("argument %q must name a kept file: its file_id, or {scope, role, path}", in.Arg)
	}
	f, err := s.files.find(ctx, a, ref, false)
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) {
			return nil, fmt.Errorf("argument %q: no such kept file that you can read: %w", in.Arg, ErrNotFound)
		}
		return nil, fmt.Errorf("argument %q: %w", in.Arg, err)
	}
	if f.Size > scripts.MaxInputBytes {
		return nil, argsErrf("argument %q: that file is %s; a script input may be at most %s",
			in.Arg, FormatBytes(f.Size), FormatBytes(scripts.MaxInputBytes))
	}
	return s.files.ReadCurrent(ctx, a, f)
}

// gatherInputs loads every declared input, as the actor, before anything
// runs.
func (s *ScriptService) gatherInputs(ctx context.Context, a FileActor, spec scripts.Spec, args map[string]any) (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, in := range spec.Inputs {
		arg, present := args[in.Arg]
		if !present || arg == nil {
			if in.Optional {
				continue
			}
			return nil, argsErrf("argument %q is required: it names the file loaded as %s", in.Arg, in.Name)
		}
		fetch, ok := s.fetchers[in.Source]
		if !ok {
			return nil, fmt.Errorf("input %s has unknown source %q", in.Name, in.Source)
		}
		data, err := fetch(ctx, a, in, arg)
		if err != nil {
			return nil, err
		}
		files[in.Name] = data
	}
	return files, nil
}

// ScriptCall says who is running a script and from where.
type ScriptCall struct {
	Caller *Caller
	// ToolJobID is the job a tool call runs under, when there is one.
	// For a named agent it leads to the agent run, whose sandbox the
	// script then runs in.
	ToolJobID *uuid.UUID
	// ScheduledJobID is set by the scheduled-script runner: the jobs row
	// this run is for.
	ScheduledJobID *uuid.UUID
}

// ScriptRun is a finished run.
type ScriptRun struct {
	RunID   uuid.UUID
	Name    string
	Scope   scripts.Scope
	Outcome *scripts.Outcome
	// InAgentRun is set when the script ran in an agent run's sandbox,
	// where its output files are still on disk.
	InAgentRun bool
}

// runnable is exactly what a run executes: the pinned bytes and spec.
type runnable struct {
	target    *target
	source    string
	spec      scripts.Spec
	sha       string
	versionID *uuid.UUID
	// number is the approved version's number; 0 for a built-in.
	number int
}

func (s *ScriptService) runnableFor(ctx context.Context, t *target) (*runnable, error) {
	if t.Builtin != nil {
		return &runnable{target: t, source: t.Builtin.Source, spec: t.Builtin.Spec, sha: t.Builtin.SHA256}, nil
	}
	v, err := s.approved(ctx, t.Script)
	if err != nil {
		return nil, err
	}
	return &runnable{target: t, source: v.Source, spec: v.Spec, sha: v.SHA256, versionID: &v.ID, number: v.Number}, nil
}

// Run executes a script's approved version with the given arguments. A
// draft never runs, nor an edit made after approval: see approved.
//
// Inside a named agent's run the script executes in that run's sandbox.
// Anywhere else Kit opens a sandbox session of its own, holding nothing
// but the arguments and the inputs the script declared, and closes it
// afterwards. There is no LLM call on either path, and no path that runs
// the script on Kit's own machine.
func (s *ScriptService) Run(ctx context.Context, call ScriptCall, ref ScriptRef, args map[string]any) (*ScriptRun, error) {
	c := call.Caller
	t, err := s.resolve(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	r, err := s.runnableFor(ctx, t)
	if err != nil {
		return nil, err
	}
	argsJSON, err := checkArgs(r.spec, args)
	if err != nil {
		return nil, err
	}
	// The actor carries a subject user only for a named agent inside a
	// run for that person. A person, and a scheduled job, never have one.
	actor := s.files.ActorFor(ctx, c, call.ToolJobID)
	files, err := s.gatherInputs(ctx, actor, r.spec, args)
	if err != nil {
		return nil, err
	}
	inv := scripts.Invocation{
		Source: []byte(r.source), Args: argsJSON, Files: files,
		Outputs: r.spec.Outputs, OutputSchema: r.spec.OutputSchema, Timeout: r.spec.Timeout(),
	}
	start := s.runStart(call, actor, r, string(argsJSON))
	out, inRun, err := s.execute(ctx, call, start, inv, actor.SubjectUserID != nil)
	if err != nil {
		return nil, err
	}
	return &ScriptRun{RunID: out.id, Name: t.name(), Scope: t.scope(), Outcome: out.outcome, InAgentRun: inRun}, nil
}

func (s *ScriptService) runStart(call ScriptCall, actor FileActor, r *runnable, args string) scripts.RunStart {
	start := scripts.RunStart{
		TenantID: call.Caller.TenantID, ScriptName: r.target.name(), SHA256: r.sha, VersionID: r.versionID,
		Trigger: scripts.TriggerPerson, RunBy: call.Caller.UserID, AgentRunID: actor.RunID,
		JobID: call.ScheduledJobID, Args: args,
	}
	if r.target.Builtin != nil {
		start.Builtin = r.target.Builtin.Name
	} else {
		start.ScriptID = &r.target.Script.ID
	}
	switch {
	case call.ScheduledJobID != nil:
		start.Trigger = scripts.TriggerJob
	case actor.RunID != nil:
		start.Trigger = scripts.TriggerAgentRun
	}
	// What an agent does for one person is not written where anyone
	// else, the agent's own later runs included, can read it back.
	if actor.SubjectUserID != nil {
		start.Args = ""
	}
	return start
}

type executed struct {
	id      uuid.UUID
	outcome *scripts.Outcome
}

// execute records the run, runs it and records how it ended. The row is
// written before anything executes, and closed on every path out,
// including a sandbox that could not be had.
func (s *ScriptService) execute(ctx context.Context, call ScriptCall, start scripts.RunStart, inv scripts.Invocation, withhold bool) (*executed, bool, error) {
	runID, err := s.store.StartRun(ctx, start)
	if err != nil {
		return nil, false, err
	}
	began := time.Now()
	var out *scripts.Outcome
	fn := func(sess scripts.Session) error {
		o, err := scripts.Execute(ctx, sess, inv)
		out = o
		return err
	}
	inRun, err := s.runGuarded(ctx, call, start, inv.Timeout, fn)
	end := scripts.RunEnd{Duration: time.Since(began)}
	if err != nil {
		end.Error = scripts.OneLine(err.Error(), 300)
	} else {
		end.OK, end.ExitCode, end.Error = out.OK(), &out.ExitCode, out.Failure()
		if !withhold {
			end.Summary = summarize(out)
		}
	}
	// A run made for one person keeps no words of theirs in the log, and
	// an error can carry them (a schema message naming an argument, a
	// path): only that it failed is recorded.
	if withhold && end.Error != "" {
		end.Error = WithheldError
	}
	// Detached: a run whose caller went away is still closed in the log.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if ferr := s.store.FinishRun(dctx, start.TenantID, runID, end); ferr != nil {
		err = errors.Join(err, ferr)
	}
	if err != nil {
		return nil, inRun, err
	}
	return &executed{id: runID, outcome: out}, inRun, nil
}

// WithheldError is all a run's row says of a failure when the run was
// made for one person.
const WithheldError = "failed: details withheld (run about one person)"

// runGuarded runs fn in the calling agent run's sandbox or in one of its
// own, and turns a panic anywhere under it into an error, so the run's
// row is always closed.
func (s *ScriptService) runGuarded(ctx context.Context, call ScriptCall, start scripts.RunStart, timeout time.Duration, fn func(scripts.Session) error) (inRun bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("script run panicked", "script", start.ScriptName, "tenant_id", start.TenantID, "panic", r)
			err = errors.New("the run stopped on an internal error")
		}
	}()
	inRun, err = s.inHost(ctx, call, start.Trigger, fn)
	if !inRun && err == nil {
		err = s.standalone(ctx, start.TenantID, timeout, fn)
	}
	return inRun, err
}

// inHost runs fn in the calling agent run's sandbox, if the call comes
// from one.
func (s *ScriptService) inHost(ctx context.Context, call ScriptCall, trigger string, fn func(scripts.Session) error) (bool, error) {
	scriptRuntime.mu.RLock()
	host := scriptRuntime.host
	scriptRuntime.mu.RUnlock()
	if host == nil || trigger != scripts.TriggerAgentRun || call.ToolJobID == nil {
		return false, nil
	}
	return host(ctx, call.Caller, call.ToolJobID, fn)
}

// standalone runs fn in a sandbox session opened for it alone and closed
// when it returns. With no sandbox configured it fails exactly as it
// does with no runner online.
func (s *ScriptService) standalone(ctx context.Context, tenantID uuid.UUID, timeout time.Duration, fn func(scripts.Session) error) error {
	scriptRuntime.mu.RLock()
	sb := scriptRuntime.sandbox
	scriptRuntime.mu.RUnlock()
	if sb == nil {
		return scripts.ErrNoRunner
	}
	sess, closeFn, err := sb.Open(ctx, tenantID, timeout+5*time.Minute)
	if err != nil {
		return err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = closeFn(cctx)
	}()
	return fn(sess)
}

// summarize is what a run's row keeps of its output.
func summarize(o *scripts.Outcome) string {
	switch {
	case o.Result != "":
		return o.Result
	case strings.TrimSpace(o.Stdout) != "":
		return o.Stdout
	}
	return o.Stderr
}
