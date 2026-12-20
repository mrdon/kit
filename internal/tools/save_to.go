package tools

import (
	"errors"
	"sync/atomic"

	"github.com/mrdon/kit/internal/services"
)

// WorkspaceSaver writes data into the sandbox workspace of the agent run
// the call belongs to. The agents app installs it; it returns the cleaned
// workspace path it wrote, or an error that says why it could not (no
// run, a bad path, too big).
type WorkspaceSaver func(ec *ExecContext, path string, data []byte) (string, error)

var workspaceSaver atomic.Pointer[WorkspaceSaver]

// SetWorkspaceSaver installs the saver. Nil removes it.
func SetWorkspaceSaver(fn WorkspaceSaver) {
	if fn == nil {
		workspaceSaver.Store(nil)
		return
	}
	workspaceSaver.Store(&fn)
}

// SaveResult is the whole of save_to for a read tool's agent handler:
//
//	if p := inp.SaveTo; p != "" {
//		return tools.SaveResult(ec, p, fullData, services.SaveFormatJSON)
//	}
//
// It writes the data into the run's workspace and returns the short
// summary the tool answers with instead of the data. Outside a sandbox run
// it fails and writes nothing. Pair it with services.SaveToField() in the
// tool's schema and, on MCP, a refusal with services.ErrSaveToMCP.
func SaveResult(ec *ExecContext, path string, data []byte, format string) (string, error) {
	save := workspaceSaver.Load()
	if save == nil {
		return "", errors.New("save_to needs a sandbox run, and none is available here")
	}
	written, err := (*save)(ec, path, data)
	if err != nil {
		return "", err
	}
	return services.SaveSummary(written, data, format), nil
}

// WorkspaceReader reads a file from the sandbox workspace of the agent run
// the call belongs to, refusing one over max bytes. The agents app installs
// it, as it does the saver.
type WorkspaceReader func(ec *ExecContext, path string, max int) ([]byte, error)

var workspaceReader atomic.Pointer[WorkspaceReader]

// SetWorkspaceReader installs the reader. Nil removes it.
func SetWorkspaceReader(fn WorkspaceReader) {
	if fn == nil {
		workspaceReader.Store(nil)
		return
	}
	workspaceReader.Store(&fn)
}

// ReadWorkspaceFile is the other half of save_to: a tool that acts on a
// file the run built (an upload) reads it here. Outside a sandbox run it
// fails and reads nothing.
func ReadWorkspaceFile(ec *ExecContext, path string, max int) ([]byte, error) {
	read := workspaceReader.Load()
	if read == nil {
		return nil, errors.New("reading a workspace file needs a sandbox run, and none is available here")
	}
	return (*read)(ec, path, max)
}
