package agents

// Sync-back: saving what a run changed under keep/ to the file store.
//
// This is the security boundary (docs/agent-sandbox.md, section 4). The
// sandbox isolates the code an agent runs; it does not vouch for the
// list of files it hands back, and the runner is the tenant's machine.
// Nothing here trusts a path, a hash or a size it was given.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strings"

	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/services"
)

// keepListMax is how many files under keep/ one sync-back looks at. The
// runner's listing stops there too (proto.MaxListedFiles); a sandbox
// implementation that returns more is cut to it.
const keepListMax = 5000

// syncReport is what one sync-back pass did.
type syncReport struct {
	saved     []string
	conflicts []syncConflict
	rejected  []syncRejection
	// failed is set when the pass could not run at all.
	failed string
	// cut is how many files were looked at when there were more under
	// keep/ than a pass takes; zero when all of them were.
	cut int
	// runFull is why nothing more can be saved once the run has kept as
	// many files as one run may; the rest are refused without being
	// read back.
	runFull string
}

type syncConflict struct {
	path, savedAs string
	// deleted: the file was deleted, not changed, while the run worked.
	deleted bool
}

type syncRejection struct{ path, why string }

func (r *syncReport) reject(path, why string) {
	r.rejected = append(r.rejected, syncRejection{path: path, why: why})
}

// syncBack saves what the run changed under keep/ to the file store. The
// caller holds w.mu. It never returns an error: what could not be saved
// is in the report, and the rest is saved anyway, because lost work is
// worse than a stray file.
func (ws *workspaces) syncBack(ctx context.Context, w *workspace) *syncReport {
	rep := &syncReport{}
	if w.sess == nil {
		return rep
	}
	listed, err := w.sess.ChangedFiles(ctx, dirKeep)
	if err != nil {
		if errors.Is(err, ErrSandboxLost) {
			rep.failed = "the sandbox was lost before its kept files could be saved"
		} else {
			rep.failed = "the sandbox's kept files could not be listed: " + cleanReason(err.Error())
		}
		slog.Error("sync-back: listing kept files", "run_id", w.run.ID, "error", err)
		return rep
	}
	// A listing that was cut short is still a listing: save what is in
	// it and say the rest was not looked at. Saving nothing would turn
	// one stray virtualenv under keep/ into a lost run.
	more := false
	for i := range listed {
		more = more || listed[i].More
	}
	if len(listed) > keepListMax {
		listed, more = listed[:keepListMax], true
	}
	if more {
		rep.cut = len(listed)
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].Path < listed[j].Path })
	for i := range listed {
		if ctx.Err() != nil {
			rep.failed = "saving kept files was cut short"
			break
		}
		ws.syncOne(ctx, w, &listed[i], rep)
	}
	return rep
}

// syncOne decides one listed file's fate. Every refusal lands in rep.
func (ws *workspaces) syncOne(ctx context.Context, w *workspace, f *SandboxFile, rep *syncReport) {
	if f.Unsyncable {
		rep.reject(f.Path, "its name can't be stored (not valid UTF-8)")
		return
	}
	// The listing is the runner's word. Take a path only if it is plainly
	// inside keep/: relative, no "..", no odd segments.
	p, err := filestore.CleanPath(f.Path)
	if err != nil || !strings.HasPrefix(p, dirKeep+"/") {
		rep.reject(f.Path, "it is not a plain path under keep/")
		return
	}
	switch {
	case f.Symlink:
		rep.reject(p, "it is a symbolic link; only regular files are kept")
		return
	case f.Oversize || f.Size > ws.files.Limits.MaxFileBytes:
		rep.reject(p, fmt.Sprintf("it is %s, over the %s cap for one file",
			services.FormatBytes(f.Size), services.FormatBytes(ws.files.Limits.MaxFileBytes)))
		return
	}
	base, hadBase := w.base[p]
	if hadBase && base.sha256 == f.SHA256 {
		return // unchanged since it was loaded
	}
	sc, rel, err := w.layout.resolve(p)
	if err != nil {
		rep.reject(p, err.Error())
		return
	}
	if rep.runFull != "" {
		rep.reject(p, rep.runFull)
		return
	}
	data, err := w.sess.ReadFile(ctx, p)
	if err != nil {
		rep.reject(p, "it could not be read back from the sandbox ("+readBackReason(err)+")")
		return
	}
	// Hash what actually arrived; the listing's hash was only a hint for
	// what to fetch.
	sum := filestore.Hash(data)
	if hadBase && base.sha256 == sum {
		return
	}
	ws.save(ctx, w, sc, p, rel, data, sum, rep)
}

func (ws *workspaces) save(ctx context.Context, w *workspace, sc filestore.Scope, p, rel string, data []byte, sum string, rep *syncReport) {
	base := w.base[p]
	suffix := ".conflict-" + services.ShortID(w.run.ID.String())
	res, err := ws.files.SaveFromRun(ctx, w.actor, sc, rel, data, base.versionID, suffix)
	if err != nil {
		rep.reject(p, saveRefusal(err))
		if errors.Is(err, services.ErrRunFileCount) {
			rep.runFull = saveRefusal(err)
		}
		if !isRefusal(err) {
			slog.Error("sync-back: saving kept file", "run_id", w.run.ID, "path", p, "error", err)
		}
		return
	}
	if res.Conflict {
		// The store's copy moved on, or was deleted; ours went beside
		// it. Leave base as it was, so the workspace copy still reads as
		// changed. The saved name can be shorter than path+suffix.
		savedAs := strings.TrimSuffix(p, rel) + res.File.Path
		rep.conflicts = append(rep.conflicts, syncConflict{path: p, savedAs: savedAs, deleted: res.Deleted})
		return
	}
	w.base[p] = baseFile{versionID: res.File.CurrentVersionID, sha256: sum}
	if !res.Unchanged {
		rep.saved = append(rep.saved, p)
	}
}

func readBackReason(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "it is gone"
	case errors.Is(err, ErrSandboxLost):
		return "the sandbox was lost"
	}
	return "it is not a regular file under the size cap"
}

// isRefusal reports whether a save was turned down by a rule, as opposed
// to failing.
func isRefusal(err error) bool {
	return errors.Is(err, services.ErrFileSecret) || errors.Is(err, services.ErrFileQuota) ||
		errors.Is(err, services.ErrFileReadOnly) || errors.Is(err, services.ErrForbidden) ||
		errors.Is(err, services.ErrFilePath)
}

func saveRefusal(err error) string {
	switch {
	case errors.Is(err, services.ErrFileSecret), errors.Is(err, services.ErrFileQuota),
		errors.Is(err, services.ErrFileReadOnly), errors.Is(err, services.ErrFilePath):
		return err.Error()
	case errors.Is(err, services.ErrForbidden):
		return "this agent may not write there"
	}
	return "it could not be saved: " + err.Error()
}
