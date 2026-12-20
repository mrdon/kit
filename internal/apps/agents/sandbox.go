// Package agents holds named, single-job agents that run Kit tasks.
package agents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ErrNoRunner is returned by Sandbox.Open when the tenant has no sandbox
// runner online with a free slot. Callers fail the tool call and block the
// task; they never fall back to running code on Kit's server.
var ErrNoRunner = errors.New("no sandbox runner online")

// ErrRunnersBusy is returned by Sandbox.Open when the tenant does have
// a runner online but every slot on it is taken. Unlike ErrNoRunner this
// passes on its own: the caller waits a little and tries again, and
// tells the model to retry rather than blocking the task.
var ErrRunnersBusy = errors.New("every sandbox runner is busy")

// ErrSandboxLost is what a session's methods return (wrapped) once its
// workspace is gone for good: the runner disconnected or the session
// expired. The run opens a fresh session on its next workspace-tool call.
var ErrSandboxLost = errors.New("sandbox session lost")

// Sandbox opens isolated workspaces for agent runs. It is the one seam
// between the agents app and the sandbox track (docs/agent-sandbox.md):
// production uses the kit-runner protocol, tests use the in-process fake.
type Sandbox interface {
	// Open starts a fresh session. One session per run, opened lazily on
	// the first workspace-tool call.
	Open(ctx context.Context, req SandboxOpenRequest) (SandboxSession, error)
}

// SandboxOpenRequest says who the session is for and how long it may live.
type SandboxOpenRequest struct {
	TenantID uuid.UUID
	// RunID is the agent_runs row the session belongs to; uuid.Nil for
	// sessions with no run (scheduled scripts).
	RunID uuid.UUID
	// Image is the sandbox image version; empty means the runner default.
	Image string
	// TTL is the longest the session may live; zero means the default.
	TTL time.Duration
}

// SandboxSession is one live workspace. Paths are relative to /workspace;
// implementations reject absolute paths and any path that escapes it.
type SandboxSession interface {
	// ID identifies the session for logs and resume.
	ID() string
	// Exec runs cmd through a shell with /workspace/tmp as the working
	// directory. A non-zero exit is a result, not an error; err is for
	// transport failures and timeouts.
	Exec(ctx context.Context, cmd string, timeout time.Duration) (SandboxExecResult, error)
	ReadFile(ctx context.Context, path string) ([]byte, error)
	WriteFile(ctx context.Context, path string, data []byte) error
	// ChangedFiles lists regular files under dir (relative to /workspace,
	// e.g. "keep") with their sha256, so the caller fetches only what
	// changed.
	ChangedFiles(ctx context.Context, dir string) ([]SandboxFile, error)
	// Close destroys the session and wipes its files. Safe to call twice.
	Close(ctx context.Context) error
}

// SandboxKilledDisk is SandboxExecResult.Killed for a command stopped
// (or refused) because the workspace is over its disk limits. A session
// in that state runs nothing more; the caller saves what it wants from
// it and closes it.
const SandboxKilledDisk = "disk budget exceeded"

// SandboxExecResult keeps stdout and stderr separate.
type SandboxExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	// TimedOut is set when the command was killed at its timeout.
	TimedOut bool
	// Killed says why the sandbox killed the command for a reason other
	// than its timeout (e.g. "disk budget exceeded"); empty otherwise.
	Killed string
}

// SandboxFile is one file in a session, as reported by ChangedFiles.
type SandboxFile struct {
	Path   string // relative to /workspace
	SHA256 string // hex
	Size   int64
	// Symlink is set for symbolic links, which sync-back must refuse.
	Symlink bool
	// Oversize is set for a file over the transfer cap: Size is real,
	// SHA256 is empty, and the file cannot be read back.
	Oversize bool
	// Unsyncable is set for a file whose name cannot be carried (not
	// valid UTF-8); Path is then a sanitized rendering for messages only.
	Unsyncable bool
	// More is set on the last entry of a listing that was cut short:
	// there are more files under the directory than the listing holds
	// (too many, or too much to hash in one go). The entries present are
	// the shallowest paths first, so the same tree always yields the
	// same part.
	More bool
}

// Surviving deploys and runner drops (docs/agent-sandbox.md, section 2).
// Additions for phase R3; the interfaces are optional, discovered by type
// assertion, so a Sandbox that implements none of them still works.

// ErrSandboxOwned is returned by Reattach when another Kit process holds
// a live lease on the run's session.
var ErrSandboxOwned = errors.New("the run's sandbox is in use by another Kit process")

// SandboxResumer is a Sandbox that can give a resuming run the session it
// had before the Kit process that was driving it went away.
type SandboxResumer interface {
	// Reattach returns the run's open session if it still exists, with
	// the outcome of a command that was in flight, if one was. A nil
	// session with a nil error means there is nothing to come back to.
	Reattach(ctx context.Context, req SandboxOpenRequest) (SandboxSession, *SandboxInterrupted, error)
}

// SandboxDetacher is a session that can be let go of without being
// destroyed, for the run's next owner to re-attach.
type SandboxDetacher interface {
	Detach(ctx context.Context) error
}

// SandboxInterrupted is what became of the command that was running when
// a session's owner went away. Exactly one field is set. The command is
// never run again, whichever it is.
type SandboxInterrupted struct {
	// Result is the command's outcome: it ran to its end.
	Result *SandboxExecResult
	// NotRun: the command never reached the sandbox.
	NotRun bool
	// ResultLost: the command ran, and its outcome can no longer be had.
	ResultLost bool
}
