package agents

// Kept files and the run path: loading them into a new sandbox, and
// saving what the run changed back to the file store.
//
// Sync-back is the security boundary (docs/agent-sandbox.md, section 4).
// The sandbox isolates the code an agent runs; it does not vouch for the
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

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/services"
)

// hydrate lays out a new session and copies in every kept file the run
// can see. The caller holds w.mu and has set w.sess.
func (ws *workspaces) hydrate(ctx context.Context, w *workspace) error {
	l, err := ws.buildLayout(ctx, w.actor)
	if err != nil {
		return err
	}
	dirs := []string{dirTmp, dirAgent, dirTenant, dirScripts}
	if l.subject != nil {
		dirs = append(dirs, dirUsers+"/"+l.subjectDir)
	}
	for _, d := range l.roleDirs() {
		dirs = append(dirs, dirRole+"/"+d)
	}
	if err := execOK(ctx, w.sess, "mkdir -p "+fromTmp(dirs)); err != nil {
		return err
	}
	files, err := ws.files.List(ctx, w.actor, services.FileRef{})
	if err != nil {
		return err
	}
	w.layout, w.base = l, map[string]baseFile{}
	var loaded int64
	var skipped []string
	for i := range files {
		f := &files[i].File
		p, ok := l.workspacePath(f)
		if !ok || f.CurrentVersionID == nil {
			continue
		}
		if len(w.base) >= hydrateMaxFiles || loaded+f.Size > hydrateMaxBytes {
			skipped = append(skipped, p)
			continue
		}
		data, err := ws.files.ReadCurrent(ctx, w.actor, f)
		if err != nil {
			return fmt.Errorf("reading %s: %w", p, err)
		}
		if err := w.sess.WriteFile(ctx, p, data); err != nil {
			return err
		}
		loaded += f.Size
		w.base[p] = baseFile{versionID: f.CurrentVersionID, sha256: f.SHA256}
	}
	if len(skipped) > 0 {
		w.notice = fmt.Sprintf("Note: %d kept files were not copied into the sandbox because together they are too large. "+
			"They are still kept; read one with get_kept_file if you need it: %s",
			len(skipped), strings.Join(firstN(skipped, 20), ", "))
	}
	// Advisory: code in the sandbox runs as the same user and could undo
	// this. What makes these folders read-only is sync-back, which never
	// saves from them.
	return execOK(ctx, w.sess, "chmod -R a-w "+fromTmp([]string{dirTenant, dirScripts}))
}

// fromTmp renders workspace paths as shell arguments relative to tmp/,
// the directory every command starts in.
func fromTmp(paths []string) string {
	quoted := make([]string, len(paths))
	for i, p := range paths {
		quoted[i] = shellQuote("../" + p)
	}
	return strings.Join(quoted, " ")
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// execOK runs a setup command that must succeed.
func execOK(ctx context.Context, sess SandboxSession, cmd string) error {
	res, err := sess.Exec(ctx, cmd, 0)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("sandbox setup failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return append(append([]string{}, s[:n]...), fmt.Sprintf("and %d more", len(s)-n))
	}
	return s
}

// syncReport is what one sync-back pass did.
type syncReport struct {
	saved     []string
	conflicts []syncConflict
	rejected  []syncRejection
	// failed is set when the pass could not run at all.
	failed string
}

type syncConflict struct{ path, savedAs string }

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
			rep.failed = "the sandbox's kept files could not be listed: " + err.Error()
		}
		slog.Error("sync-back: listing kept files", "run_id", w.run.ID, "error", err)
		return rep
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
		rep.reject(p, syncPathReason(err))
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
		if !isRefusal(err) {
			slog.Error("sync-back: saving kept file", "run_id", w.run.ID, "path", p, "error", err)
		}
		return
	}
	if res.Conflict {
		// The store's copy moved on; ours went beside it. Leave base as
		// it was, so the workspace copy still reads as changed.
		rep.conflicts = append(rep.conflicts, syncConflict{path: p, savedAs: p + suffix})
		return
	}
	w.base[p] = baseFile{versionID: res.File.CurrentVersionID, sha256: sum}
	if !res.Unchanged {
		rep.saved = append(rep.saved, p)
	}
}

func syncPathReason(err error) string {
	if errors.Is(err, errReadOnlyDir) {
		return "keep/tenant/ is read-only to agents; tenant files are written by people"
	}
	return err.Error()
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
		errors.Is(err, services.ErrFileReadOnly) || errors.Is(err, services.ErrForbidden)
}

func saveRefusal(err error) string {
	switch {
	case errors.Is(err, services.ErrFileSecret), errors.Is(err, services.ErrFileQuota), errors.Is(err, services.ErrFileReadOnly):
		return err.Error()
	case errors.Is(err, services.ErrForbidden):
		return "this agent may not write there"
	}
	return "it could not be saved: " + err.Error()
}

// report tells the run's task what sync-back refused or set aside, once.
// Nothing to say means no comment.
func (ws *workspaces) report(ctx context.Context, w *workspace, rep *syncReport) {
	var lines []string
	say := func(key, line string) {
		if !w.told[key] {
			w.told[key] = true
			lines = append(lines, line)
		}
	}
	if rep.failed != "" {
		say("failed:"+rep.failed, "- Nothing more could be saved: "+rep.failed+".")
	}
	for _, c := range rep.conflicts {
		say("conflict:"+c.path, fmt.Sprintf("- %s was changed by someone else while this run was working, so this run's copy was saved beside it as %s. Nothing was overwritten.", c.path, c.savedAs))
	}
	for _, r := range rep.rejected {
		say("rejected:"+r.path+":"+r.why, fmt.Sprintf("- %s was not kept: %s.", r.path, r.why))
	}
	if len(lines) == 0 || w.run.TaskID == nil {
		return
	}
	text := "Kept files from run " + services.ShortID(w.run.ID.String()) + ":\n" + strings.Join(lines, "\n")
	if err := task.Service().AddComment(ctx, w.actor.Caller, *w.run.TaskID, text); err != nil {
		slog.Error("sync-back: commenting on task", "run_id", w.run.ID, "error", err)
	}
}

// FileNote is one entry of finish_task_run's files: a kept file and the
// one line that says what it is for.
type FileNote struct {
	Path string
	Note string
}

// fileNotes reads finish_task_run's files argument.
func fileNotes(args toolArgs) []FileNote {
	raw, _ := args["files"].([]any)
	var out []FileNote
	for _, v := range raw {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		p, _ := m["path"].(string)
		n, _ := m["note"].(string)
		if strings.TrimSpace(p) != "" {
			out = append(out, FileNote{Path: strings.TrimSpace(p), Note: strings.TrimSpace(n)})
		}
	}
	return out
}

// keepFilesAtFinish runs when finish_task_run is about to end a run:
// it saves the workspace's kept files (the sandbox itself closes when the
// stretch ends), applies the notes the agent gave, and notes every new
// file it left undescribed as "created by run X". It returns what to add
// to the run's summary: the list of files that got that default note.
func (s *AgentService) keepFilesAtFinish(ctx context.Context, run *Run, notes []FileNote) string {
	ws := s.work
	actor, l, err := ws.actorAndLayout(ctx, s, run)
	if err != nil {
		slog.Error("finish: preparing kept files", "run_id", run.ID, "error", err)
		return ""
	}
	rep := &syncReport{}
	if w := ws.get(run.ID); w != nil {
		w.mu.Lock()
		defer w.mu.Unlock()
		rep = ws.syncBack(ctx, w)
		defer func() { ws.report(ctx, w, rep) }()
	}
	for _, n := range notes {
		if n.Note == "" {
			continue
		}
		if err := ws.setNote(ctx, actor, l, n); err != nil {
			rep.reject(n.Path, "its note was not saved ("+err.Error()+")")
		}
	}
	unnoted, err := ws.files.NoteNewFiles(ctx, actor, createdByNote(run.ID))
	if err != nil {
		slog.Error("finish: noting new kept files", "run_id", run.ID, "error", err)
		return ""
	}
	var paths []string
	for i := range unnoted {
		if p, ok := l.workspacePath(&unnoted[i]); ok {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return ""
	}
	return fmt.Sprintf("\n\nKept without a note (marked %q): %s", createdByNote(run.ID), strings.Join(paths, ", "))
}

func (ws *workspaces) setNote(ctx context.Context, actor services.FileActor, l *layout, n FileNote) error {
	p, err := cleanWorkspacePath(n.Path)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(p, dirKeep+"/") {
		p = dirKeep + "/" + p // "agent/x.csv" for "keep/agent/x.csv"
	}
	sc, rel, err := l.resolve(p)
	if err != nil {
		return errors.New(syncPathReason(err))
	}
	if err := ws.files.SetNote(ctx, actor, sc, rel, n.Note); err != nil {
		if errors.Is(err, services.ErrNotFound) {
			return errors.New("no kept file at that path")
		}
		return err
	}
	return nil
}

// actorAndLayout builds the file actor and folder layout for a run from
// scratch, for the paths that have no live workspace to ask.
func (ws *workspaces) actorAndLayout(ctx context.Context, s *AgentService, run *Run) (services.FileActor, *layout, error) {
	c, err := s.agentCaller(ctx, run.TenantID, run.AgentUserID)
	if err != nil {
		return services.FileActor{}, nil, err
	}
	actor := services.FileActor{Caller: c, SubjectUserID: run.OnBehalfOf, RunID: &run.ID}
	l, err := ws.buildLayout(ctx, actor)
	return actor, l, err
}

// keptFilesIndexMax caps the index a run is shown.
const keptFilesIndexMax = 100

// keptFilesIndex lists the kept files a run can see, one line each: path
// in the workspace, size, note and what last changed it. Contents are
// never included; the agent reads a file when it needs it.
func (ws *workspaces) keptFilesIndex(ctx context.Context, actor services.FileActor, l *layout) (string, error) {
	files, err := ws.files.List(ctx, actor, services.FileRef{})
	if err != nil {
		return "", err
	}
	var lines []string
	for i := range files {
		f := &files[i].File
		p, ok := l.workspacePath(f)
		if !ok {
			continue
		}
		note := f.Note
		if note == "" {
			note = "(no note)"
		}
		lines = append(lines, fmt.Sprintf("- %s (%s): %s; %s", p, services.FormatBytes(f.Size), note, services.LastChanged(f)))
	}
	sort.Strings(lines)
	if extra := len(lines) - keptFilesIndexMax; extra > 0 {
		lines = append(lines[:keptFilesIndexMax], fmt.Sprintf("- ...and %d more; list_kept_files shows them all.", extra))
	}
	return strings.Join(lines, "\n"), nil
}
