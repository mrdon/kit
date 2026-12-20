package agents

// Kept files and the run path: loading them into a new sandbox, the
// notes a run gives them when it finishes, and the index the next run is
// shown. Saving what a run changed is syncback.go.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/services"
)

// hydrate lays out a new session and copies in every kept file the run
// can see. The caller holds w.mu and has set w.sess.
//
// One file that cannot be loaded never stops the session: it is skipped
// and the agent is told. Any member of a role can save a file there, so
// a file that broke hydration would lock every agent of the role out of
// its sandbox.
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
	var tooBig, broken []string
	for i := range files {
		f := &files[i].File
		p, ok := l.workspacePath(f)
		if !ok || f.CurrentVersionID == nil {
			continue
		}
		if len(w.base) >= hydrateMaxFiles || loaded+f.Size > hydrateMaxBytes {
			tooBig = append(tooBig, p)
			continue
		}
		if err := ws.loadOne(ctx, w, f, p); err != nil {
			if errors.Is(err, ErrSandboxLost) || ctx.Err() != nil {
				return err
			}
			slog.Warn("kept file not loaded into sandbox", "run_id", w.run.ID, "file_id", f.ID, "error", err)
			broken = append(broken, p)
			continue
		}
		loaded += f.Size
		w.base[p] = baseFile{versionID: f.CurrentVersionID, sha256: f.SHA256}
	}
	w.notice = hydrateNotice(tooBig, broken)
	if err := ws.hydrateScripts(ctx, w, l); err != nil {
		return err
	}
	// Advisory: code in the sandbox runs as the same user and could undo
	// this. What makes these folders read-only is sync-back, which never
	// saves from them.
	return execOK(ctx, w.sess, "chmod -R a-w "+fromTmp(l.readOnlyDirs()))
}

func (ws *workspaces) loadOne(ctx context.Context, w *workspace, f *filestore.File, p string) error {
	data, err := ws.files.ReadCurrent(ctx, w.actor, f)
	if err != nil {
		return fmt.Errorf("reading %s: %w", p, err)
	}
	return w.sess.WriteFile(ctx, p, data)
}

// hydrateNotice tells the model, once, which kept files are not in its
// sandbox.
func hydrateNotice(tooBig, broken []string) string {
	var parts []string
	if len(tooBig) > 0 {
		parts = append(parts, fmt.Sprintf("Note: %d kept files were not copied into the sandbox because together they are too large. "+
			"They are still kept; read one with get_kept_file if you need it: %s", len(tooBig), showPaths(tooBig, 20)))
	}
	if len(broken) > 0 {
		parts = append(parts, fmt.Sprintf("Note: %d kept files could not be copied into the sandbox (a file and a folder with the same name, most likely). "+
			"They are still kept and unchanged; read one with get_kept_file if you need it: %s", len(broken), showPaths(broken, 20)))
	}
	return strings.Join(parts, "\n")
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
		return fmt.Errorf("sandbox setup failed (exit %d): %s", res.ExitCode, cleanReason(res.Stderr))
	}
	return nil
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
			continue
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
		return err
	}
	err = ws.files.SetRunNote(ctx, actor, sc, rel, n.Note)
	switch {
	case errors.Is(err, services.ErrNotFound):
		return errors.New("no kept file at that path")
	case errors.Is(err, services.ErrNotThisRuns):
		// A run describes what it made. It does not get to put words on
		// a file it only read.
		return errors.New("this run did not save that file, so it can't describe it")
	case errors.Is(err, services.ErrForbidden):
		return errors.New("this agent may not write there")
	}
	return err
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
//
// Paths and notes are other people's and other agents' words, on their
// way into a system prompt. Each is quoted, cut short and kept to one
// line here, and the template presents the list as data.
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
		note := "(none)"
		if f.Note != "" {
			note = promptQuote(f.Note, filestore.MaxNoteRunes)
		}
		lines = append(lines, fmt.Sprintf("- path %s | %s | note %s | %s",
			promptQuote(p, indexPathMax), services.FormatBytes(f.Size), note, services.LastChanged(f)))
	}
	sort.Strings(lines)
	if extra := len(lines) - keptFilesIndexMax; extra > 0 {
		lines = append(lines[:keptFilesIndexMax], fmt.Sprintf("- ...and %d more; list_kept_files shows them all.", extra))
	}
	return strings.Join(lines, "\n"), nil
}

// indexPathMax is how much of a path the index shows.
const indexPathMax = 200

// promptQuote renders untrusted text for a prompt: cut to limit runes,
// in double quotes with control characters escaped, and with angle
// brackets escaped so it cannot close the block it is shown in.
func promptQuote(s string, limit int) string {
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit]) + "…"
	}
	q := strconv.Quote(s)
	q = strings.ReplaceAll(q, "<", `\u003c`)
	return strings.ReplaceAll(q, ">", `\u003e`)
}
