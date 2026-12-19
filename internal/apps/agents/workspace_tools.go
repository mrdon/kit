package agents

// The workspace tools: bash, read_file, write_file, edit_file and glob.
// Ordinary function tools in Kit's registry, granted per agent like any
// other. They exist only inside an agent run, so they are not on the MCP
// surface: a harness on MCP has its own shell (docs/agent-sandbox.md,
// section 1).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

const (
	toolBash      = "bash"
	toolReadFile  = "read_file"
	toolWriteFile = "write_file"
	toolEditFile  = "edit_file"
	toolGlob      = "glob"

	defaultBashTimeout = 2 * time.Minute
	maxBashTimeout     = 10 * time.Minute
	globMax            = 200
)

const wsPathDesc = "Path relative to /workspace (e.g. keep/agent/leads.csv, tmp/out.txt), or absolute under /workspace."

// workspaceTools is the metadata for the workspace tools. Their effect
// is internal: the sandbox is the agent's own scratch space with no
// network and no route to Kit, so they never ask for approval.
var workspaceTools = []services.ToolMeta{
	{
		Name: toolBash, Effect: services.EffectInternal,
		Description: "Run a shell command in your sandbox: a private Linux machine with Python and no network. " +
			"Commands start in /workspace/tmp. Returns the exit code, stdout and stderr; long output is cut in the middle.",
		Schema: services.PropsReq(map[string]any{
			"command":         services.Field("string", "The command, run with sh -c."),
			"timeout_seconds": services.Field("integer", "Kill the command after this long. Default 120, at most 600."),
		}, "command"),
	},
	{
		Name: toolReadFile, Effect: services.EffectInternal,
		Description: "Read a text file from your sandbox. Long files are cut; use offset and limit to read further.",
		Schema: services.PropsReq(map[string]any{
			"path":   services.Field("string", wsPathDesc),
			"offset": services.Field("integer", "First line to return, counting from 1."),
			"limit":  services.Field("integer", "How many lines to return (default and most: 2000)."),
		}, "path"),
	},
	{
		Name: toolWriteFile, Effect: services.EffectInternal,
		Description: "Write a text file in your sandbox, replacing it if it exists and creating its folders. " +
			"This is also how data from your other tools gets into the sandbox: fetch it, then write it in.",
		Schema: services.PropsReq(map[string]any{
			"path":    services.Field("string", wsPathDesc),
			"content": services.Field("string", "The file's full text."),
		}, "path", "content"),
	},
	{
		Name: toolEditFile, Effect: services.EffectInternal,
		Description: "Change part of a text file in your sandbox: replace old_string with new_string. " +
			"old_string must appear exactly once unless replace_all is set.",
		Schema: services.PropsReq(map[string]any{
			"path":        services.Field("string", wsPathDesc),
			"old_string":  services.Field("string", "The exact text to replace."),
			"new_string":  services.Field("string", "What to put in its place."),
			"replace_all": services.Field("boolean", "Replace every occurrence instead of requiring exactly one."),
		}, "path", "old_string", "new_string"),
	},
	{
		Name: toolGlob, Effect: services.EffectInternal,
		Description: "Find files in your sandbox by name pattern. * matches within one folder, ** across folders: " +
			"keep/**/*.csv finds every CSV under keep.",
		Schema: services.PropsReq(map[string]any{
			"pattern": services.Field("string", "The pattern, relative to path."),
			"path":    services.Field("string", "Folder to search, relative to /workspace. Default: the whole workspace."),
		}, "pattern"),
	},
}

// isWorkspaceTool reports whether name is one of the workspace tools.
func isWorkspaceTool(name string) bool {
	for _, m := range workspaceTools {
		if m.Name == name {
			return true
		}
	}
	return false
}

// registerWorkspaceTools puts the workspace tools on the registry of a
// named agent's run. Nobody else gets them: a person at Slack or a
// scheduled job has no run and no sandbox.
func registerWorkspaceTools(r *tools.Registry, caller *services.Caller, svc *AgentService) {
	if caller == nil || !caller.AgentUser {
		return
	}
	for _, meta := range workspaceTools {
		r.Register(tools.Def{
			Name:        meta.Name,
			Description: meta.Description,
			Schema:      meta.Schema,
			// The sandbox is the agent's own; there is nothing for a
			// person to approve, and an approved call would run in the
			// approver's registry, which has no sandbox.
			DenyCallerGate: true,
			Handler:        workspaceHandler(meta.Name, svc),
		})
	}
}

func workspaceHandler(name string, svc *AgentService) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		args := toolArgs{}
		if len(input) > 0 {
			if err := json.Unmarshal(input, &args); err != nil {
				return "", fmt.Errorf("parsing input: %w", err)
			}
		}
		w, err := svc.workspaceFor(ec)
		if err != nil {
			return "", err
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		sess, err := svc.work.session(ec.Ctx, w)
		if errors.Is(err, ErrNoRunner) {
			svc.blockNoRunner(ec.Ctx, w)
			return "", errors.New(ErrNoRunner.Error() + ": this task has been blocked until one is back. Nothing was run")
		}
		if err != nil {
			return "", err
		}
		out, err := callWorkspaceTool(ec.Ctx, w, sess, name, args)
		if errors.Is(err, ErrSandboxLost) {
			svc.work.lose(ec.Ctx, w)
			return "", errors.New("the sandbox was lost (its runner disconnected). Files in tmp/ and unsaved changes under keep/ are gone. " +
				"Your next call opens a fresh sandbox with your kept files as they were last saved")
		}
		if err != nil {
			return "", err
		}
		if w.notice != "" {
			out, w.notice = out+"\n\n"+w.notice, ""
		}
		return out, nil
	}
}

// workspaceFor finds the live workspace of the run a tool call belongs to.
func (s *AgentService) workspaceFor(ec *tools.ExecContext) (*workspace, error) {
	notInRun := errors.New("the workspace tools only work inside an agent's run")
	if ec.TaskID == nil || ec.User == nil || ec.Tenant == nil {
		return nil, notInRun
	}
	run, err := getRunByJob(ec.Ctx, s.pool, ec.Tenant.ID, *ec.TaskID)
	if err != nil {
		return nil, err
	}
	if run == nil || run.AgentUserID != ec.User.ID {
		return nil, notInRun
	}
	w := s.work.get(run.ID)
	if w == nil {
		return nil, notInRun
	}
	return w, nil
}

func callWorkspaceTool(ctx context.Context, w *workspace, sess SandboxSession, name string, args toolArgs) (string, error) {
	switch name {
	case toolBash:
		return wsBash(ctx, sess, args)
	case toolReadFile:
		return wsRead(ctx, sess, args)
	case toolWriteFile:
		return wsWrite(ctx, w, sess, args)
	case toolEditFile:
		return wsEdit(ctx, w, sess, args)
	case toolGlob:
		return wsGlob(ctx, sess, args)
	}
	return "", fmt.Errorf("unknown workspace tool: %s", name)
}

func wsBash(ctx context.Context, sess SandboxSession, args toolArgs) (string, error) {
	cmd, _ := args["command"].(string)
	if strings.TrimSpace(cmd) == "" {
		return "", errors.New("command is required")
	}
	timeout := defaultBashTimeout
	if n := args.intOr("timeout_seconds", 0); n > 0 {
		timeout = min(time.Duration(n)*time.Second, maxBashTimeout)
	}
	res, err := sess.Exec(ctx, cmd, timeout)
	if err != nil && !res.TimedOut {
		if errors.Is(err, ErrSandboxLost) {
			return "", err
		}
		return "", fmt.Errorf("the command could not be run in the sandbox: %w", err)
	}
	return formatExec(res, timeout), nil
}

func wsRead(ctx context.Context, sess SandboxSession, args toolArgs) (string, error) {
	p, err := cleanWorkspacePath(args.str("path"))
	if err != nil {
		return "", err
	}
	data, err := sess.ReadFile(ctx, p)
	if err != nil {
		return "", readError(p, err)
	}
	if !utf8.Valid(data) || bytes.ContainsRune(data, 0) {
		return fmt.Sprintf("%s is not a text file (%s). Inspect it with bash.", p, services.FormatBytes(int64(len(data)))), nil
	}
	return clipLines(string(data), args.intOr("offset", 1), args.intOr("limit", 0)), nil
}

func readError(p string, err error) error {
	switch {
	case errors.Is(err, ErrSandboxLost):
		return err
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("no such file: %s", p)
	}
	return fmt.Errorf("could not read %s: %w", p, err)
}

// checkWritable refuses a write to a read-only folder and returns a note
// for a path under keep/ that will not be saved.
func checkWritable(w *workspace, p string) (string, error) {
	if readOnlyPath(p) {
		return "", fmt.Errorf("%s is read-only: keep/tenant/ and scripts/ can't be written from a run", p)
	}
	if p != dirKeep && !strings.HasPrefix(p, dirKeep+"/") {
		return "", nil
	}
	if _, _, err := w.layout.resolve(p); err != nil {
		return "\nNote: this file will NOT be kept after the run (" + syncPathReason(err) + ").", nil
	}
	return "", nil
}

func wsWrite(ctx context.Context, w *workspace, sess SandboxSession, args toolArgs) (string, error) {
	p, err := cleanWorkspacePath(args.str("path"))
	if err != nil {
		return "", err
	}
	content, ok := args["content"].(string)
	if !ok {
		return "", errors.New("content is required")
	}
	if len(content) > filestore.MaxFileBytes {
		return "", fmt.Errorf("content is over the %d MB cap for one file", filestore.MaxFileBytes>>20)
	}
	note, err := checkWritable(w, p)
	if err != nil {
		return "", err
	}
	if err := sess.WriteFile(ctx, p, []byte(content)); err != nil {
		return "", writeError(p, err)
	}
	return fmt.Sprintf("Wrote %s to %s.%s", services.FormatBytes(int64(len(content))), p, note), nil
}

func writeError(p string, err error) error {
	if errors.Is(err, ErrSandboxLost) {
		return err
	}
	return fmt.Errorf("could not write %s: %w", p, err)
}

func wsEdit(ctx context.Context, w *workspace, sess SandboxSession, args toolArgs) (string, error) {
	p, err := cleanWorkspacePath(args.str("path"))
	if err != nil {
		return "", err
	}
	oldText, _ := args["old_string"].(string)
	newText, _ := args["new_string"].(string)
	if oldText == "" {
		return "", errors.New("old_string is required; to create a file use write_file")
	}
	note, err := checkWritable(w, p)
	if err != nil {
		return "", err
	}
	data, err := sess.ReadFile(ctx, p)
	if err != nil {
		return "", readError(p, err)
	}
	text := string(data)
	n := strings.Count(text, oldText)
	switch {
	case n == 0:
		return "", fmt.Errorf("old_string was not found in %s; read the file and copy the text exactly", p)
	case n > 1 && !args.boolean("replace_all"):
		return "", fmt.Errorf("old_string appears %d times in %s; add surrounding text to make it unique, or set replace_all", n, p)
	}
	text = strings.ReplaceAll(text, oldText, newText)
	if err := sess.WriteFile(ctx, p, []byte(text)); err != nil {
		return "", writeError(p, err)
	}
	return fmt.Sprintf("Edited %s (%d replacement%s).%s", p, n, plural(n), note), nil
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func wsGlob(ctx context.Context, sess SandboxSession, args toolArgs) (string, error) {
	pattern := args.str("pattern")
	if pattern == "" {
		return "", errors.New("pattern is required")
	}
	base := "."
	if raw := args.str("path"); raw != "" {
		var err error
		if base, err = cleanWorkspacePath(raw); err != nil {
			return "", err
		}
	}
	re, err := globRegexp(pattern)
	if err != nil {
		return "", err
	}
	// find prints paths relative to base; a file name with a newline in
	// it is simply not found this way.
	res, err := sess.Exec(ctx, "cd "+shellQuote("../"+base)+" && find . \\( -type f -o -type l \\) | head -n 50000", time.Minute)
	if err != nil {
		if errors.Is(err, ErrSandboxLost) {
			return "", err
		}
		return "", fmt.Errorf("could not list the sandbox: %w", err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("no such folder: %s", base)
	}
	var matches []string
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		rel := strings.TrimPrefix(line, "./")
		if rel != "" && re.MatchString(rel) {
			matches = append(matches, strings.TrimPrefix(base+"/"+rel, "./"))
		}
	}
	if len(matches) == 0 {
		return "No files match.", nil
	}
	sort.Strings(matches)
	extra := ""
	if len(matches) > globMax {
		extra = fmt.Sprintf("\n...and %d more. Narrow the pattern.", len(matches)-globMax)
		matches = matches[:globMax]
	}
	return strings.Join(matches, "\n") + extra, nil
}

// globRegexp compiles a glob: ** crosses folders, * and ? stay within one.
func globRegexp(pattern string) (*regexp.Regexp, error) {
	pattern = strings.TrimPrefix(pattern, "./")
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case strings.HasPrefix(pattern[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(pattern[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c >= utf8.RuneSelf:
			b.WriteByte(c) // part of a multi-byte character: literal
		default:
			b.WriteString(regexp.QuoteMeta(string(rune(c))))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, fmt.Errorf("pattern %q is not a valid glob", pattern)
	}
	return re, nil
}
