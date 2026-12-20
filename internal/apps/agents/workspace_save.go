package agents

// save_to for read tools: the tools package hands a tool's full result to
// saveToWorkspace, which writes it into the run's sandbox so the data
// never passes through the model (docs/agent-tasks-and-subagents.md,
// section 5). It follows write_file's rules, plus: scratch only, never
// under keep/.

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// saveToPath checks a save_to path and returns it cleaned. Only paths
// relative to the workspace are accepted, and not the kept or read-only
// folders: save_to is for raw data to process, and a file worth keeping is
// copied into keep/ deliberately.
func saveToPath(w *workspace, raw string) (string, error) {
	if strings.HasPrefix(strings.TrimSpace(raw), "/") {
		return "", fmt.Errorf("save_to %q: use a path relative to the workspace, like raw/data.json", raw)
	}
	p, err := cleanWorkspacePath(raw)
	if err != nil {
		return "", fmt.Errorf("save_to: %w", err)
	}
	if p == "." || strings.HasSuffix(raw, "/") {
		return "", fmt.Errorf("save_to %q must name a file, like raw/data.json", raw)
	}
	if p == dirKeep || strings.HasPrefix(p, dirKeep+"/") {
		return "", fmt.Errorf("save_to %q is under keep/, which is saved after the run: save to raw/ or tmp/, then copy what is worth keeping with bash", raw)
	}
	if _, err := checkWritable(w, p); err != nil {
		return "", fmt.Errorf("save_to: %w", err)
	}
	return p, nil
}

// saveToWorkspace is the tools.WorkspaceSaver of agent runs.
func (a *AgentsApp) saveToWorkspace(ec *tools.ExecContext, raw string, data []byte) (string, error) {
	if a.svc == nil {
		return "", errors.New("save_to needs a sandbox run, and none is available here")
	}
	w, err := a.svc.workspaceFor(ec)
	if err != nil {
		return "", errors.New("save_to only works inside an agent's run, which has a sandbox workspace to save into")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(data) > filestore.MaxFileBytes {
		return "", fmt.Errorf("the result is %s, over the %d MB cap for one file in the sandbox: nothing was saved. "+
			"Ask for less (a shorter date range, fewer locations) and save it in pieces",
			services.FormatBytes(int64(len(data))), filestore.MaxFileBytes>>20)
	}
	if w.diskFull {
		return "", errors.New("the sandbox is over its disk limits: nothing was saved")
	}
	// The layout, which says what is read-only, exists once the sandbox is open.
	sess, err := a.svc.openSession(ec.Ctx, w)
	if err != nil {
		return "", err
	}
	p, err := saveToPath(w, raw)
	if err != nil {
		return "", err
	}
	if err := sess.WriteFile(ec.Ctx, p, data); err != nil {
		if errors.Is(err, ErrSandboxLost) {
			a.svc.work.lose(ec.Ctx, w)
			return "", errors.New("the sandbox was lost (its runner disconnected): nothing was saved. Try the call again")
		}
		return "", fmt.Errorf("could not save %s (the sandbox may be out of disk): %w", p, err)
	}
	return p, nil
}

// readWorkspaceFile is the tools.WorkspaceReader of agent runs: a tool that
// acts on a file the run built (a gated upload) reads it here. The path is
// relative to the workspace and may be anywhere in it, keep/ included.
func (a *AgentsApp) readWorkspaceFile(ec *tools.ExecContext, raw string, max int) ([]byte, error) {
	if a.svc == nil {
		return nil, errors.New("reading a workspace file needs a sandbox run, and none is available here")
	}
	w, err := a.svc.workspaceFor(ec)
	if err != nil {
		return nil, errors.New("this only works inside an agent's run, which has a sandbox workspace to read from")
	}
	if strings.HasPrefix(strings.TrimSpace(raw), "/") {
		return nil, fmt.Errorf("%q: use a path relative to the workspace, like raw/report.pdf", raw)
	}
	p, err := cleanWorkspacePath(raw)
	if err != nil {
		return nil, err
	}
	if p == "." || strings.HasSuffix(raw, "/") {
		return nil, fmt.Errorf("%q must name a file", raw)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	sess, err := a.svc.openSession(ec.Ctx, w)
	if err != nil {
		return nil, err
	}
	data, err := sess.ReadFile(ec.Ctx, p)
	if err != nil {
		if errors.Is(err, ErrSandboxLost) {
			a.svc.work.lose(ec.Ctx, w)
			return nil, errors.New("the sandbox was lost (its runner disconnected): try the call again")
		}
		return nil, fmt.Errorf("could not read %s from the workspace (does it exist?): %w", p, err)
	}
	if len(data) > max {
		return nil, fmt.Errorf("%s is %s, over the %s cap: nothing was read",
			p, services.FormatBytes(int64(len(data))), services.FormatBytes(int64(max)))
	}
	return data, nil
}
