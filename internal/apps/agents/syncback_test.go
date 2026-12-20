package agents

// Sync-back is the security boundary: these tests hand it a sandbox that
// lies. The stub below is a runner that reports whatever listing the test
// gives it, the way a compromised runner on a tenant's machine could.

import (
	"context"
	"errors"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/services"
)

// stubSandbox keeps files in memory and runs nothing. planted files are
// in every new session, as if code in the sandbox had written them; extra
// is appended to every listing; unreadable paths are listed but can't be
// read back.
type stubSandbox struct {
	mu         sync.Mutex
	opened     int
	files      map[string][]byte
	planted    map[string]string
	extra      []SandboxFile
	unreadable map[string]bool
	// openErrs are returned by Open, one per call, before any succeeds.
	openErrs []error
	// failWrite paths can't be written (hydration of them fails).
	failWrite map[string]bool
	// panicRead makes ReadFile of that path panic, as a broken sandbox
	// implementation might.
	panicRead string
	// onExec, when set, answers every command.
	onExec func(cmd string) SandboxExecResult
}

func (s *stubSandbox) Open(context.Context, SandboxOpenRequest) (SandboxSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.openErrs) > 0 {
		err := s.openErrs[0]
		s.openErrs = s.openErrs[1:]
		return nil, err
	}
	s.opened++
	s.files = map[string][]byte{}
	for p, content := range s.planted {
		s.files[p] = []byte(content)
	}
	return &stubSession{sb: s, id: uuid.NewString()}, nil
}

type stubSession struct {
	sb *stubSandbox
	id string
}

func (s *stubSession) ID() string { return s.id }

func (s *stubSession) Exec(_ context.Context, cmd string, _ time.Duration) (SandboxExecResult, error) {
	if s.sb.onExec != nil {
		return s.sb.onExec(cmd), nil
	}
	return SandboxExecResult{}, nil
}

func (s *stubSession) ReadFile(_ context.Context, path string) ([]byte, error) {
	s.sb.mu.Lock()
	defer s.sb.mu.Unlock()
	if s.sb.panicRead != "" && path == s.sb.panicRead {
		panic("sandbox implementation bug")
	}
	data, ok := s.sb.files[path]
	if !ok || s.sb.unreadable[path] {
		return nil, fs.ErrNotExist
	}
	return data, nil
}

func (s *stubSession) WriteFile(_ context.Context, path string, data []byte) error {
	s.sb.mu.Lock()
	defer s.sb.mu.Unlock()
	if s.sb.failWrite[path] {
		return errors.New("is a directory")
	}
	s.sb.files[path] = append([]byte(nil), data...)
	return nil
}

func (s *stubSession) ChangedFiles(_ context.Context, dir string) ([]SandboxFile, error) {
	s.sb.mu.Lock()
	defer s.sb.mu.Unlock()
	var out []SandboxFile
	for p, data := range s.sb.files {
		if strings.HasPrefix(p, dir+"/") {
			out = append(out, SandboxFile{Path: p, SHA256: filestore.Hash(data), Size: int64(len(data))})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return append(out, s.sb.extra...), nil
}

func (s *stubSession) Close(context.Context) error { return nil }

// runWriting runs one task whose agent writes the given files with
// write_file and finishes, and returns the agent's comments on the task.
func (w *world) runWriting(a *AgentDetail, files map[string]string) string {
	w.t.Helper()
	tk := w.assign("Do the work", a.UserID)
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		w.llm.script(callTool(toolWriteFile, map[string]any{"path": p, "content": files[p]}))
	}
	w.llm.script(callTool(toolFinishTaskRun, map[string]any{"summary": "Done.", "outcome": OutcomeDone}))
	w.runDue()
	_, events := w.taskNow(tk.ID)
	return strings.Join(commentsBy(events, a.UserID), "\n")
}

// Everything on section 4's list is refused, each with a line on the
// task, and the two honest files beside them are still saved.
func TestSyncBack_RefusesEverythingOnTheList(t *testing.T) {
	w := newWorld(t)
	stub := &stubSandbox{
		unreadable: map[string]bool{"keep/agent/device": true},
		// write_file refuses keep/tenant/ itself; code in the sandbox
		// can still write there, and sync-back must not save it.
		planted: map[string]string{"keep/tenant/policy.md": "agents may not write here"},
	}
	// What a hostile runner adds to its listing. Each of these claims a
	// small, hashed, regular file.
	sum := filestore.Hash([]byte("x"))
	stub.extra = []SandboxFile{
		{Path: "keep/agent/../../etc/passwd", SHA256: sum, Size: 1},
		{Path: "../outside.txt", SHA256: sum, Size: 1},
		{Path: "/etc/shadow", SHA256: sum, Size: 1},
		{Path: "tmp/scratch.txt", SHA256: sum, Size: 1},
		{Path: "keep/agent/link", Symlink: true},
		{Path: "keep/agent/huge.bin", Size: 30 << 20, Oversize: true},
		{Path: "keep/agent/quiet-huge.bin", SHA256: sum, Size: 30 << 20},
		{Path: `keep/agent/bad\xffname`, Size: 4, Unsyncable: true},
		{Path: "keep/agent/device", SHA256: sum, Size: 1},
	}
	w.useSandbox(stub)
	a := w.agent("Hostile Host", toolWriteFile)

	notes := w.runWriting(a, map[string]string{
		"keep/agent/ok.csv":               "a,b\n",
		"keep/role/marketing/plan.md":     "the plan",
		"keep/role/kitchen/menu.md":       "a role this agent does not hold",
		"keep/agent/users/maya/notes.md":  "this run has no subject user",
		"keep/stray.txt":                  "in no kept folder",
		"keep/agent/.env":                 "DEBUG=1",
		"keep/agent/setup.md":             "use key sk-ant-api03-" + strings.Repeat("A", 40),
		"keep/agent/id_rsa":               "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----",
		"keep/agent/users/passwd-like.md": "under the reserved users/ folder",
	})

	kept := w.kept()
	if len(kept) != 2 || kept["agent:ok.csv"] != "a,b\n" || kept["role:plan.md"] != "the plan" {
		t.Errorf("kept = %v, want exactly agent:ok.csv and role:plan.md", keys(kept))
	}
	for _, refused := range []string{
		"keep/agent/../../etc/passwd", "../outside.txt", "/etc/shadow", "tmp/scratch.txt",
		"keep/agent/link", "keep/agent/huge.bin", "keep/agent/quiet-huge.bin", `keep/agent/bad\xffname`,
		"keep/agent/device", "keep/tenant/policy.md", "keep/role/kitchen/menu.md",
		"keep/agent/users/maya/notes.md", "keep/stray.txt", "keep/agent/.env", "keep/agent/setup.md",
		"keep/agent/id_rsa", "keep/agent/users/passwd-like.md",
	} {
		if !strings.Contains(notes, strconv.Quote(refused)+" was not kept") {
			t.Errorf("the task should say %s was not kept; comments:\n%s", refused, notes)
		}
	}
	if n := strings.Count(notes, "vault"); n < 3 {
		t.Errorf("each refused secret should point to the vault (%d mentions); comments:\n%s", n, notes)
	}
	if strings.Contains(notes, "sk-ant-api03") {
		t.Error("the refusal must not repeat the secret")
	}
	// Nothing reached the blob store either: a refused file leaves no bytes.
	var blobs int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*) FROM file_blobs WHERE tenant_id = $1`, w.tenant.ID).Scan(&blobs); err != nil || blobs != 2 {
		t.Errorf("blobs = %d (%v), want 2", blobs, err)
	}
}

// A run may keep only so many files and bytes; what is over is refused
// and said so, and what fit is saved.
func TestSyncBack_PerRunCountAndSizeCaps(t *testing.T) {
	w := newWorld(t)
	w.useSandbox(&stubSandbox{})
	limits := w.svc.work.files.Limits
	t.Cleanup(func() { w.svc.work.files.Limits = limits })
	a := w.agent("Prolific Agent", toolWriteFile)

	w.svc.work.files.Limits.RunFiles = 2
	notes := w.runWriting(a, map[string]string{
		"keep/agent/a.txt": "one", "keep/agent/b.txt": "two", "keep/agent/c.txt": "three",
	})
	if kept := w.kept(); len(kept) != 2 || kept["agent:c.txt"] != "" {
		t.Errorf("kept = %v, want the first two only", keys(kept))
	}
	if !strings.Contains(notes, `"keep/agent/c.txt" was not kept`) || !strings.Contains(notes, "quota") {
		t.Errorf("the task should say c.txt went over the run's cap; comments:\n%s", notes)
	}

	w.svc.work.files.Limits = limits
	w.svc.work.files.Limits.RunBytes = 10
	notes = w.runWriting(a, map[string]string{
		"keep/agent/d.txt": "12345678", "keep/agent/e.txt": "123456789",
	})
	if kept := w.kept(); kept["agent:d.txt"] == "" || kept["agent:e.txt"] != "" {
		t.Errorf("kept = %v, want d.txt and not e.txt", keys(kept))
	}
	if !strings.Contains(notes, `"keep/agent/e.txt" was not kept`) {
		t.Errorf("the task should say e.txt went over the run's size cap; comments:\n%s", notes)
	}
}

// Two writers, one file. The store's copy changed after the run loaded
// it, so the run's copy is saved beside it and nobody's work is lost.
func TestSyncBack_VersionConflictIsSavedBesideAndCommented(t *testing.T) {
	w := newWorld(t)
	w.useSandbox(&stubSandbox{})
	a := w.agent("Co-author", toolWriteFile, toolReadFile)
	files := w.svc.work.files
	plan := services.FileRef{Scope: "role", Role: roleMarketing, Path: "plan.md"}
	if _, err := files.Put(w.ctx, services.FileActor{Caller: w.maya}, plan, []byte("v1"), nil); err != nil {
		t.Fatalf("seeding the role file: %v", err)
	}

	tk := w.assign("Revise the plan", a.UserID)
	w.llm.onCall = func(n int) {
		if n == 2 { // the run has loaded v1; Maya edits while it works
			if _, err := files.Put(w.ctx, services.FileActor{Caller: w.maya}, plan, []byte("v2 by Maya"), nil); err != nil {
				t.Errorf("Maya's edit: %v", err)
			}
		}
	}
	t.Cleanup(func() { w.llm.onCall = nil })
	w.llm.script(
		callTool(toolReadFile, map[string]any{"path": "keep/role/marketing/plan.md"}),
		callTool(toolWriteFile, map[string]any{"path": "keep/role/marketing/plan.md", "content": "v2 by the agent"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Revised.", "outcome": OutcomeDone}),
	)
	w.runDue()

	run := w.onlyRun()
	side := "plan.md.conflict-" + shortID(run.ID)
	kept := w.kept()
	if kept["role:plan.md"] != "v2 by Maya" || kept["role:"+side] != "v2 by the agent" {
		t.Fatalf("kept = %v; want Maya's version in place and the run's beside it as %s", kept, side)
	}
	_, events := w.taskNow(tk.ID)
	notes := strings.Join(commentsBy(events, a.UserID), "\n")
	if !strings.Contains(notes, "keep/role/marketing/"+side) || !strings.Contains(notes, "Nothing was overwritten") {
		t.Errorf("the task should say where the run's copy went; comments:\n%s", notes)
	}
	if n := strings.Count(notes, "was changed by someone else"); n != 1 {
		t.Errorf("the conflict should be reported once, got %d times:\n%s", n, notes)
	}

	// A file nobody else touched is a plain new version, not a conflict.
	w.assign("Revise again", a.UserID)
	w.llm.onCall = nil
	w.llm.script(
		callTool(toolWriteFile, map[string]any{"path": "keep/role/marketing/plan.md", "content": "v3 by the agent"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "Revised.", "outcome": OutcomeDone}),
	)
	w.runDue()
	if got := w.kept()["role:plan.md"]; got != "v3 by the agent" {
		t.Errorf("plan.md = %q, want the second run's version", got)
	}
}

// A sandbox that can't be listed saves nothing and says so, rather than
// failing the run or guessing.
func TestSyncBack_LostSandboxIsReportedNotFatal(t *testing.T) {
	w := newWorld(t)
	w.useSandbox(&lostAtListing{stubSandbox: &stubSandbox{}})
	a := w.agent("Unlucky Agent", toolWriteFile)
	notes := w.runWriting(a, map[string]string{"keep/agent/a.txt": "one"})
	if w.onlyRun().Status != StatusCompleted {
		t.Errorf("run = %s, want completed", w.onlyRun().Status)
	}
	if len(w.kept()) != 0 || !strings.Contains(notes, "sandbox was lost") {
		t.Errorf("kept %v; the task should say the sandbox was lost: %s", w.kept(), notes)
	}
}

type lostAtListing struct{ *stubSandbox }

func (l *lostAtListing) Open(ctx context.Context, req SandboxOpenRequest) (SandboxSession, error) {
	sess, err := l.stubSandbox.Open(ctx, req)
	return &lostSession{SandboxSession: sess}, err
}

type lostSession struct{ SandboxSession }

func (*lostSession) ChangedFiles(context.Context, string) ([]SandboxFile, error) {
	return nil, errors.Join(ErrSandboxLost, errors.New("runner gone"))
}
