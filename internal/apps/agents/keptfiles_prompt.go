package agents

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"unicode"

	"github.com/mrdon/kit/internal/services"
)

// fileNotesSchema is finish_task_run's files argument.
var fileNotesSchema = map[string]any{
	"type":        "array",
	"description": "A one-line note (at most 200 characters) for each file this run kept or changed under keep/, so the next run knows what it is for. Notes for files this run did not save are ignored.",
	"items": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": services.Field("string", "The file's path, e.g. keep/agent/leads.csv."),
			"note": services.Field("string", "What the file is and how it is used, in one line."),
		},
		"required": []string{"path", "note"},
	},
}

// filesPromptData is what system_agent_run.tmpl is given about kept
// files. Show is false for an agent with neither workspace nor kept-file
// tools: it could do nothing with the list.
type filesPromptData struct {
	Show bool
	// Workspace is true when the agent has a sandbox to open.
	Workspace bool
	// SubjectDir and SubjectName describe keep/agent/users/<dir>/ in a
	// run with a subject user.
	SubjectDir  string
	SubjectName string
	// RoleDirs are the role folders the agent may write;
	// ReadOnlyRoleDirs those it may only read (the everyone role).
	RoleDirs         []string
	ReadOnlyRoleDirs []string
	// Index lists the kept files the run can see, one per line.
	Index string
}

// safeName makes a display name fit to sit in a sentence of the system
// prompt: one line, no markup, not long.
func safeName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == '`' || r == '<' || r == '>' || r == '#' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	if r := []rune(name); len(r) > 80 {
		name = string(r[:80])
	}
	return strings.TrimSpace(name)
}

// filesPrompt builds the kept-files part of a run's system prompt: the
// index of what it can see, never the contents.
func (s *AgentService) filesPrompt(ctx context.Context, run *Run) filesPromptData {
	granted, err := listGrantedTools(ctx, s.pool, run.TenantID, run.AgentUserID)
	if err != nil {
		slog.Error("run prompt: listing granted tools", "run_id", run.ID, "error", err)
		return filesPromptData{}
	}
	d := filesPromptData{Workspace: slices.ContainsFunc(granted, isWorkspaceTool)}
	hasFileTool := slices.ContainsFunc(granted, func(name string) bool {
		return slices.ContainsFunc(services.FileTools, func(m services.ToolMeta) bool { return m.Name == name })
	})
	if !d.Workspace && !hasFileTool {
		return filesPromptData{}
	}
	actor, l, err := s.work.actorAndLayout(ctx, s, run)
	if err != nil {
		slog.Error("run prompt: kept-file layout", "run_id", run.ID, "error", err)
		return filesPromptData{}
	}
	d.Show = true
	d.SubjectDir, d.SubjectName = l.subjectDir, safeName(l.subjectName)
	for _, dir := range l.roleDirs() {
		if l.readOnlyRoles[dir] {
			d.ReadOnlyRoleDirs = append(d.ReadOnlyRoleDirs, dir)
		} else {
			d.RoleDirs = append(d.RoleDirs, dir)
		}
	}
	if d.Index, err = s.work.keptFilesIndex(ctx, actor, l); err != nil {
		slog.Error("run prompt: kept-file index", "run_id", run.ID, "error", err)
	}
	return d
}
