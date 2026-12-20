package scripts

// The one way a library script is executed. Kit writes the source, the
// arguments and the declared input files into a sandbox session, runs
// one fixed command, and reads the declared outputs back. The sandbox
// has no network and no route to Kit; nothing here ever runs code on
// Kit's own machine.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/google/uuid"
)

// Session is the part of a sandbox session a script run needs. Paths are
// relative to /workspace; commands start in /workspace/tmp.
type Session interface {
	Exec(ctx context.Context, cmd string, timeout time.Duration) (ExecResult, error)
	ReadFile(ctx context.Context, path string) ([]byte, error)
	WriteFile(ctx context.Context, path string, data []byte) error
}

// ExecResult is the outcome of one command.
type ExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	TimedOut bool
	// Killed says why the sandbox stopped the command, other than its
	// timeout; empty otherwise.
	Killed string
}

// Sandbox opens a fresh session for a run that is not inside an agent
// run. Its errors are the sandbox seam's: no runner online, runners busy.
type Sandbox interface {
	Open(ctx context.Context, tenantID uuid.UUID, ttl time.Duration) (Session, func(context.Context) error, error)
}

// Where things sit in the workspace, relative to /workspace.
const (
	dirIn  = "in"
	dirOut = "out"
	dirRun = ".run"
	// ArgsFile is the arguments, as JSON, under in/.
	ArgsFile = "args.json"
	// ResultFile is what a script with an output schema writes under out/.
	ResultFile = "result.json"
	// scriptFile is where the approved source is written for each run.
	scriptFile = dirRun + "/script.py"
)

// prepareCmd empties the run's folders. command is the one command a run
// executes. Neither holds anything a caller chose: no script name, no
// argument and no file name reaches a shell.
const (
	prepareCmd = "rm -rf ../" + dirIn + " ../" + dirOut + " ../" + dirRun +
		" && mkdir -p ../" + dirIn + " ../" + dirOut + " ../" + dirRun
	command = "KIT_IN=../" + dirIn + " KIT_OUT=../" + dirOut + " python3 -I ../" + scriptFile
)

// Invocation is one run: exactly these bytes, these arguments, these
// files.
type Invocation struct {
	Source []byte
	// Args is the validated arguments as JSON, written to in/args.json.
	Args []byte
	// Files are the declared inputs by name, written under in/.
	Files map[string][]byte
	// Outputs are the declared output files to read from out/.
	Outputs []string
	// OutputSchema, when set, makes out/result.json required and checked.
	OutputSchema json.RawMessage
	Timeout      time.Duration
}

// Outcome is what a run produced.
type Outcome struct {
	ExitCode int
	Stdout   string
	Stderr   string
	TimedOut bool
	Killed   string
	// Outputs holds each declared output file the script wrote, clipped.
	Outputs map[string]string
	// Result is out/result.json for a script with an output schema.
	Result string
	// Problem says why a run that exited cleanly still failed: a missing
	// output, or a result that does not match the schema.
	Problem  string
	Duration time.Duration
}

// OK reports whether the run succeeded.
func (o *Outcome) OK() bool {
	return o.ExitCode == 0 && !o.TimedOut && o.Killed == "" && o.Problem == ""
}

// Failure describes a failed run in one line, without the script's own
// output; empty for a run that succeeded.
func (o *Outcome) Failure() string {
	switch {
	case o.TimedOut:
		return "timed out"
	case o.Killed != "":
		return "stopped by the sandbox: " + OneLine(o.Killed, 100)
	case o.ExitCode != 0:
		return fmt.Sprintf("exited with code %d", o.ExitCode)
	}
	return o.Problem
}

// Execute runs one invocation in a session. An error is a failure to run
// at all (the sandbox was lost, a file could not be written); a script
// that ran and failed is an Outcome.
func Execute(ctx context.Context, sess Session, inv Invocation) (*Outcome, error) {
	start := time.Now()
	if err := setUp(ctx, sess, inv); err != nil {
		return nil, err
	}
	timeout := inv.Timeout
	if timeout <= 0 || timeout > MaxTimeout {
		timeout = DefaultTimeout
	}
	res, err := sess.Exec(ctx, command, timeout)
	if err != nil && !res.TimedOut {
		return nil, fmt.Errorf("running the script: %w", err)
	}
	out := &Outcome{
		ExitCode: res.ExitCode, TimedOut: res.TimedOut, Killed: res.Killed,
		Stdout: ClipOutput(res.Stdout, MaxOutputBytes), Stderr: ClipOutput(res.Stderr, MaxOutputBytes),
		Outputs: map[string]string{},
	}
	if out.OK() {
		if err := collect(ctx, sess, inv, out); err != nil {
			return nil, err
		}
	}
	out.Duration = time.Since(start)
	return out, nil
}

func setUp(ctx context.Context, sess Session, inv Invocation) error {
	res, err := sess.Exec(ctx, prepareCmd, 30*time.Second)
	if err != nil {
		return fmt.Errorf("preparing the sandbox: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("preparing the sandbox failed (exit %d): %s", res.ExitCode, OneLine(res.Stderr, 200))
	}
	args := inv.Args
	if len(args) == 0 {
		args = []byte("{}")
	}
	if err := sess.WriteFile(ctx, dirIn+"/"+ArgsFile, args); err != nil {
		return fmt.Errorf("writing arguments: %w", err)
	}
	for name, data := range inv.Files {
		clean, err := CleanFileName(name)
		if err != nil {
			return err
		}
		if err := sess.WriteFile(ctx, dirIn+"/"+clean, data); err != nil {
			return fmt.Errorf("writing input %s: %w", clean, err)
		}
	}
	if err := sess.WriteFile(ctx, scriptFile, withCookie(inv.Source)); err != nil {
		return fmt.Errorf("writing the script: %w", err)
	}
	return nil
}

// encodingCookie pins the file Python runs to UTF-8, so no declaration
// in the source can change how its bytes are decoded.
const encodingCookie = "# -*- coding: utf-8 -*-\n"

// withCookie puts the cookie on line 1; the source starts on line 2.
func withCookie(src []byte) []byte {
	return append([]byte(encodingCookie), src...)
}

// collect reads the declared outputs of a run that exited cleanly.
func collect(ctx context.Context, sess Session, inv Invocation, out *Outcome) error {
	for _, name := range inv.Outputs {
		clean, err := CleanFileName(name)
		if err != nil {
			return err
		}
		data, err := sess.ReadFile(ctx, dirOut+"/"+clean)
		if errors.Is(err, fs.ErrNotExist) {
			out.Problem = "did not write its declared output " + clean
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading output %s: %w", clean, err)
		}
		out.Outputs[clean] = ClipOutput(string(data), MaxOutputBytes)
	}
	if len(inv.OutputSchema) == 0 {
		return nil
	}
	data, err := sess.ReadFile(ctx, dirOut+"/"+ResultFile)
	if errors.Is(err, fs.ErrNotExist) {
		out.Problem = "did not write out/" + ResultFile + ", which its output schema requires"
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the result: %w", err)
	}
	if len(data) > MaxOutputBytes {
		out.Problem = fmt.Sprintf("wrote a result of %d bytes; the most is %d", len(data), MaxOutputBytes)
		return nil
	}
	if err := ValidateAs(inv.OutputSchema, data, "result"); err != nil {
		out.Problem = "wrote a result that does not match its output schema: " + OneLine(err.Error(), 200)
		return nil
	}
	out.Result = string(data)
	return nil
}

// The sandbox seam's two "not now" answers, as this package names them.
// An implementation of Sandbox returns an error matching one of these
// (as well as the seam's own) when no session can be opened.
var (
	// ErrNoRunner: the tenant has no sandbox runner online. Nothing runs,
	// and nothing falls back to Kit's own machine.
	ErrNoRunner = errors.New("no sandbox runner online")
	// ErrRunnersBusy: every slot on the tenant's runners is taken.
	ErrRunnersBusy = errors.New("every sandbox runner is busy")
)
