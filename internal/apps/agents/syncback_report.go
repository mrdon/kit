package agents

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/services"
)

// What sync-back tells the run's task. Every path in the report was
// chosen by code in the sandbox, or by the runner, and a task comment is
// read by people and put in front of the next agent: so each path is
// quoted and cut short, each reason is one clean line, and the comment
// has a length.
const (
	reportPathMax  = 200
	reportMaxLines = 20
	reportMaxBytes = 6000
)

// showPath renders a path from the sandbox for a person or a model.
func showPath(p string) string {
	if len(p) > reportPathMax {
		p = strings.ToValidUTF8(p[:reportPathMax], "") + "…"
	}
	return strconv.Quote(p)
}

// showPaths renders at most n paths, and how many were left out.
func showPaths(paths []string, n int) string {
	shown := make([]string, 0, n+1)
	for i, p := range paths {
		if i == n {
			shown = append(shown, fmt.Sprintf("and %d more", len(paths)-n))
			break
		}
		shown = append(shown, showPath(p))
	}
	return strings.Join(shown, ", ")
}

// cleanReason makes an error's text one short line with no control
// characters.
func cleanReason(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			return ' '
		case unicode.IsControl(r) || !unicode.IsPrint(r):
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 2*reportPathMax {
		s = strings.ToValidUTF8(s[:2*reportPathMax], "") + "…"
	}
	return s
}

// reportLines is what a report has to say that the task has not been
// told already.
func reportLines(w *workspace, rep *syncReport) []string {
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
	if rep.cut > 0 {
		say("cut", fmt.Sprintf("- There were more than %d files under keep/. Only the first %d (the shallowest folders first) were looked at; the rest were NOT kept.", rep.cut, rep.cut))
	}
	for _, c := range rep.conflicts {
		what := "was changed by someone else"
		if c.deleted {
			what = "was deleted by someone else"
		}
		say("conflict:"+c.path, fmt.Sprintf("- %s %s while this run was working, so this run's copy was saved beside it as %s. Nothing was overwritten or brought back.",
			showPath(c.path), what, showPath(c.savedAs)))
	}
	for _, r := range rep.rejected {
		say("rejected:"+r.path+":"+r.why, fmt.Sprintf("- %s was not kept: %s.", showPath(r.path), cleanReason(r.why)))
	}
	return lines
}

// report tells the run's task what sync-back refused or set aside, once.
// Nothing to say means no comment.
func (ws *workspaces) report(ctx context.Context, w *workspace, rep *syncReport) {
	lines := reportLines(w, rep)
	if len(lines) == 0 {
		return
	}
	if w.run.TaskID == nil {
		ws.reportOnRun(w, lines)
		return
	}
	if extra := len(lines) - reportMaxLines; extra > 0 {
		lines = append(lines[:reportMaxLines], fmt.Sprintf("- ...and %d more like these.", extra))
	}
	text := "Kept files from run " + services.ShortID(w.run.ID.String()) + ":\n" + strings.Join(lines, "\n")
	if len(text) > reportMaxBytes {
		text = strings.ToValidUTF8(text[:reportMaxBytes], "") + "\n- ...(cut short)"
	}
	if err := task.Service().AddComment(ctx, w.actor.Caller, *w.run.TaskID, text); err != nil {
		slog.Error("sync-back: commenting on task", "run_id", w.run.ID, "error", err)
	}
}

// reportOnRun is report for a run with no task (a scheduled run): what
// sync-back refused is held until the run has ended and then put on the
// run itself, after its summary, where get_agent_run shows it
// (noteOnRun). A run about one person shows its summary to admins while
// its transcript stays with that person, and the paths were chosen by
// code working on that person's data: so there the note gives the count
// and no path.
func (ws *workspaces) reportOnRun(w *workspace, lines []string) {
	text := fmt.Sprintf("- %d kept-file problem(s) when this run saved; the details are withheld because the run was about one person.", len(lines))
	if w.run.OnBehalfOf == nil {
		if extra := len(lines) - reportMaxLines; extra > 0 {
			lines = append(lines[:reportMaxLines], fmt.Sprintf("- ...and %d more like these.", extra))
		}
		text = strings.Join(lines, "\n")
		if len(text) > reportMaxBytes {
			text = strings.ToValidUTF8(text[:reportMaxBytes], "") + "\n- ...(cut short)"
		}
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.runNotes == nil {
		ws.runNotes = map[uuid.UUID]string{}
	}
	if prev := ws.runNotes[w.run.ID]; prev != "" {
		text = prev + "\n" + text
	}
	ws.runNotes[w.run.ID] = text
}

// noteOnRun appends what reportOnRun held to a scheduled run's summary,
// once the run has ended: ending a run writes its summary whole, so a
// note added earlier would be lost. A run parked on an approval keeps
// its note for the stretch that ends it.
func (ws *workspaces) noteOnRun(ctx context.Context, run *Run) {
	ws.mu.Lock()
	text := ws.runNotes[run.ID]
	ws.mu.Unlock()
	if text == "" {
		return
	}
	tag, err := ws.pool.Exec(ctx, `
		UPDATE agent_runs SET summary = summary || $3
		WHERE tenant_id = $1 AND id = $2
		  AND status NOT IN ('queued', 'running', 'waiting_decision')`,
		run.TenantID, run.ID, "\n\nKept files:\n"+text)
	if err != nil {
		slog.Error("sync-back: noting on run", "run_id", run.ID, "error", err)
		return
	}
	if tag.RowsAffected() > 0 {
		ws.mu.Lock()
		delete(ws.runNotes, run.ID)
		ws.mu.Unlock()
	}
}
