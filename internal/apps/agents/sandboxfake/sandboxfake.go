// Package sandboxfake is an in-process agents.Sandbox for tests. It is NOT
// a sandbox: commands run as the test process, with its privileges, on
// this machine. The real implementation is the kit-runner protocol
// (docs/agent-sandbox.md).
//
// It can only be built by a test. New takes a testing.TB, which nothing
// but the testing package can supply, and a Sandbox not made by New
// refuses to open a session. It lives in its own package, rather than
// next to the interface, so that importing "testing" here never reaches
// the production binary.
package sandboxfake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents"
)

// defaultTimeout bounds a command given no timeout.
const defaultTimeout = 30 * time.Second

// Sandbox implements agents.Sandbox on local temp directories, one per
// session, each laid out like the real workspace (tmp/ and keep/).
type Sandbox struct {
	// Offline makes Open fail with agents.ErrNoRunner, as when a tenant
	// has no runner connected.
	Offline bool
	// MaxFileBytes is the transfer cap: a larger file is listed as
	// Oversize and can't be read or written. Zero means 25 MB, the real
	// runner's cap.
	MaxFileBytes int64
	// MaxListedFiles is how many files one listing returns before it is
	// cut short (the last entry then has More set). Zero means 5000, the
	// real runner's cap.
	MaxListedFiles int

	// root is where session directories are made. Set only by New, so a
	// zero Sandbox (one not made in a test) can't open anything.
	root string

	mu     sync.Mutex
	opened []agents.SandboxOpenRequest
	live   map[string]bool // session ids not yet closed
	// boxes are the sandboxes still standing, by run (resume.go).
	boxes map[uuid.UUID]*box
	// stall is how long calls wait before they go on (Blip).
	stall time.Duration
	// released ends the wait of calls made through dead handles (Crash).
	released chan struct{}
}

var (
	_ agents.Sandbox        = (*Sandbox)(nil)
	_ agents.SandboxResumer = (*Sandbox)(nil)
)

// New returns a fake that keeps its sessions under a temp directory the
// test owns and cleans up.
func New(tb testing.TB) *Sandbox {
	tb.Helper()
	f := &Sandbox{root: tb.TempDir(), live: map[string]bool{}, boxes: map[uuid.UUID]*box{}, released: make(chan struct{})}
	// Registered after TempDir's own cleanup, so it runs first: a session
	// a test left open may hold read-only directories, which RemoveAll
	// can't empty.
	tb.Cleanup(func() { makeWritable(f.root) })
	return f
}

// Live is how many sessions are open and not yet closed.
func (f *Sandbox) Live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.live)
}

func (f *Sandbox) maxFile() int64 {
	if f.MaxFileBytes > 0 {
		return f.MaxFileBytes
	}
	return 25 << 20
}

func (f *Sandbox) maxListed() int {
	if f.MaxListedFiles > 0 {
		return f.MaxListedFiles
	}
	return 5000
}

// makeWritable gives the owner back write access to every directory
// under root, so the tree can be removed.
func makeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec // a test's own temp directory
		}
		return nil
	})
}

// Root is the directory session workspaces are made in, for a test that
// needs to look at one from outside.
func (f *Sandbox) Root() string { return f.root }

// Opened returns the requests Open has served, in order.
func (f *Sandbox) Opened() []agents.SandboxOpenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agents.SandboxOpenRequest(nil), f.opened...)
}

// Open implements Sandbox.
func (f *Sandbox) Open(_ context.Context, req agents.SandboxOpenRequest) (agents.SandboxSession, error) {
	if f.root == "" {
		return nil, errors.New("sandboxfake: not built with New; the fake only works in tests")
	}
	if f.Offline {
		return nil, agents.ErrNoRunner
	}
	id := "fake-" + uuid.NewString()
	dir := filepath.Join(f.root, id)
	for _, sub := range []string{"tmp", "keep"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("creating fake workspace: %w", err)
		}
	}
	bx := &box{}
	sess := &session{id: id, dir: dir, owner: f, box: bx}
	bx.holder, bx.last = sess, sess
	f.mu.Lock()
	f.opened = append(f.opened, req)
	f.live[id] = true
	if req.RunID != uuid.Nil {
		f.boxes[req.RunID] = bx
	}
	f.mu.Unlock()
	return sess, nil
}

// session is one handle on a sandbox. A sandbox outlives a handle that
// was detached or whose "Kit process" crashed; see resume.go.
type session struct {
	id    string
	dir   string // stands in for /workspace
	owner *Sandbox
	box   *box
}

func (s *session) ID() string { return s.id }

// resolve maps a workspace-relative path to a real one, refusing absolute
// paths and anything that climbs out of the workspace.
func (s *session) resolve(path string) (string, error) {
	if path == "" {
		return "", errors.New("path is empty")
	}
	if filepath.IsAbs(path) || strings.HasPrefix(path, "/") {
		return "", fmt.Errorf("path %q must be relative to the workspace", path)
	}
	clean := filepath.Clean(path)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the workspace", path)
	}
	return filepath.Join(s.dir, clean), nil
}

// Exec implements agents.SandboxSession: sh -c in tmp/, stdout and stderr apart.
func (s *session) Exec(ctx context.Context, cmd string, timeout time.Duration) (agents.SandboxExecResult, error) {
	if err := s.usable(); err != nil {
		return agents.SandboxExecResult{}, err
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return s.execOnce(ctx, cmd, timeout)
}

// run is the command itself: sh -c in tmp/.
func (s *session) run(ctx context.Context, cmd string, timeout time.Duration) (agents.SandboxExecResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	c := exec.CommandContext(runCtx, "sh", "-c", cmd)
	c.Dir = filepath.Join(s.dir, "tmp")
	c.Stdout, c.Stderr = &stdout, &stderr
	// Don't wait on a grandchild that outlives the killed shell.
	c.WaitDelay = time.Second
	err := c.Run()

	res := agents.SandboxExecResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		res.TimedOut, res.ExitCode = true, -1
		return res, fmt.Errorf("command timed out after %s: %w", timeout, context.DeadlineExceeded)
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return res, nil
	case errors.As(err, &exitErr):
		res.ExitCode = exitErr.ExitCode()
		return res, nil // a failing command is a result, not an error
	}
	return res, fmt.Errorf("running command: %w", err)
}

// ReadFile implements agents.SandboxSession.
func (s *session) ReadFile(_ context.Context, path string) ([]byte, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}
	full, err := s.resolve(path)
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(full); err == nil && (!info.Mode().IsRegular() || info.Size() > s.owner.maxFile()) {
		return nil, fmt.Errorf("reading %s: not a regular file under the size cap", path)
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return data, nil
}

// WriteFile implements agents.SandboxSession, creating parent directories.
func (s *session) WriteFile(_ context.Context, path string, data []byte) error {
	if err := s.usable(); err != nil {
		return err
	}
	full, err := s.resolve(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return fmt.Errorf("creating directory for %s: %w", path, err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// ChangedFiles implements agents.SandboxSession: every regular file and symlink
// under dir, sorted by path. A symlink is reported, never followed.
func (s *session) ChangedFiles(_ context.Context, dir string) ([]agents.SandboxFile, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}
	root, err := s.resolve(dir)
	if err != nil {
		return nil, err
	}
	var out []agents.SandboxFile
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) && p == root {
				return fs.SkipAll // no such directory: no files
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		f, err := s.describe(p, d)
		if err != nil || f == nil {
			return err
		}
		out = append(out, *f)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", dir, err)
	}
	// As the real runner does: shallowest folders first, by name within
	// a depth, and no more than the cap, saying so on the last entry.
	sort.Slice(out, func(i, j int) bool {
		di, dj := strings.Count(out[i].Path, "/"), strings.Count(out[j].Path, "/")
		if di != dj {
			return di < dj
		}
		return out[i].Path < out[j].Path
	})
	if limit := s.owner.maxListed(); len(out) > limit {
		out = out[:limit]
		out[limit-1].More = true
	}
	return out, nil
}

// describe builds the agents.SandboxFile for one directory entry, or nil for
// something that is neither a regular file nor a symlink.
func (s *session) describe(p string, d fs.DirEntry) (*agents.SandboxFile, error) {
	rel, err := filepath.Rel(s.dir, p)
	if err != nil {
		return nil, err
	}
	rel = filepath.ToSlash(rel)
	info, err := d.Info()
	if err != nil {
		return nil, err
	}
	if d.Type()&fs.ModeSymlink != 0 {
		return &agents.SandboxFile{Path: rel, Symlink: true, Size: info.Size()}, nil
	}
	if !d.Type().IsRegular() {
		return nil, nil //nolint:nilnil // sockets, devices: not part of a workspace
	}
	if !utf8.ValidString(rel) {
		return &agents.SandboxFile{Path: fmt.Sprintf("%q", rel), Size: info.Size(), Unsyncable: true}, nil
	}
	if info.Size() > s.owner.maxFile() {
		return &agents.SandboxFile{Path: rel, Size: info.Size(), Oversize: true}, nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return &agents.SandboxFile{Path: rel, SHA256: hex.EncodeToString(sum[:]), Size: info.Size()}, nil
}

// Close implements agents.SandboxSession: wipes the workspace. Safe to call twice.
func (s *session) Close(_ context.Context) error {
	s.box.mu.Lock()
	defer s.box.mu.Unlock()
	if s.box.closed || s.box.holder != s {
		return nil // closed already, or no longer this handle's to close
	}
	s.box.closed = true
	s.owner.forget(s.id)
	makeWritable(s.dir)
	if err := os.RemoveAll(s.dir); err != nil {
		return fmt.Errorf("wiping fake workspace: %w", err)
	}
	return nil
}
