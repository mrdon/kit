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
