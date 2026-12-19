package agents

// An in-process Sandbox for tests. It is NOT a sandbox: commands run as
// the test process, with its privileges, on this machine. Nothing in
// production may construct one; the real implementation is the kit-runner
// protocol (docs/agent-sandbox.md).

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
	"time"

	"github.com/google/uuid"
)

// fakeSandboxDefaultTimeout bounds a command given no timeout.
const fakeSandboxDefaultTimeout = 30 * time.Second

// FakeSandbox implements Sandbox on local temp directories, one per
// session, each laid out like the real workspace (tmp/ and keep/).
type FakeSandbox struct {
	// Root is where session directories are made. Tests pass t.TempDir().
	Root string
	// Offline makes Open fail with ErrNoRunner, as when a tenant has no
	// runner connected.
	Offline bool

	mu     sync.Mutex
	opened []SandboxOpenRequest
}

// NewFakeSandbox returns a fake that keeps its sessions under root.
func NewFakeSandbox(root string) *FakeSandbox { return &FakeSandbox{Root: root} }

// Opened returns the requests Open has served, in order.
func (f *FakeSandbox) Opened() []SandboxOpenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]SandboxOpenRequest(nil), f.opened...)
}

// Open implements Sandbox.
func (f *FakeSandbox) Open(_ context.Context, req SandboxOpenRequest) (SandboxSession, error) {
	if f.Offline {
		return nil, ErrNoRunner
	}
	id := "fake-" + uuid.NewString()
	dir := filepath.Join(f.Root, id)
	for _, sub := range []string{"tmp", "keep"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("creating fake workspace: %w", err)
		}
	}
	f.mu.Lock()
	f.opened = append(f.opened, req)
	f.mu.Unlock()
	return &fakeSandboxSession{id: id, dir: dir}, nil
}

type fakeSandboxSession struct {
	id  string
	dir string // stands in for /workspace

	mu     sync.Mutex
	closed bool
}

var errSandboxClosed = errors.New("sandbox session is closed")

func (s *fakeSandboxSession) ID() string { return s.id }

func (s *fakeSandboxSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// resolve maps a workspace-relative path to a real one, refusing absolute
// paths and anything that climbs out of the workspace.
func (s *fakeSandboxSession) resolve(path string) (string, error) {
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

// Exec implements SandboxSession: sh -c in tmp/, stdout and stderr apart.
func (s *fakeSandboxSession) Exec(ctx context.Context, cmd string, timeout time.Duration) (SandboxExecResult, error) {
	if s.isClosed() {
		return SandboxExecResult{}, errSandboxClosed
	}
	if timeout <= 0 {
		timeout = fakeSandboxDefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	c := exec.CommandContext(runCtx, "sh", "-c", cmd)
	c.Dir = filepath.Join(s.dir, "tmp")
	c.Stdout, c.Stderr = &stdout, &stderr
	// Don't wait on a grandchild that outlives the killed shell.
	c.WaitDelay = time.Second
	err := c.Run()

	res := SandboxExecResult{Stdout: stdout.String(), Stderr: stderr.String()}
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

// ReadFile implements SandboxSession.
func (s *fakeSandboxSession) ReadFile(_ context.Context, path string) ([]byte, error) {
	if s.isClosed() {
		return nil, errSandboxClosed
	}
	full, err := s.resolve(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return data, nil
}

// WriteFile implements SandboxSession, creating parent directories.
func (s *fakeSandboxSession) WriteFile(_ context.Context, path string, data []byte) error {
	if s.isClosed() {
		return errSandboxClosed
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

// ChangedFiles implements SandboxSession: every regular file and symlink
// under dir, sorted by path. A symlink is reported, never followed.
func (s *fakeSandboxSession) ChangedFiles(_ context.Context, dir string) ([]SandboxFile, error) {
	if s.isClosed() {
		return nil, errSandboxClosed
	}
	root, err := s.resolve(dir)
	if err != nil {
		return nil, err
	}
	var out []SandboxFile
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
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// describe builds the SandboxFile for one directory entry, or nil for
// something that is neither a regular file nor a symlink.
func (s *fakeSandboxSession) describe(p string, d fs.DirEntry) (*SandboxFile, error) {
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
		return &SandboxFile{Path: rel, Symlink: true, Size: info.Size()}, nil
	}
	if !d.Type().IsRegular() {
		return nil, nil //nolint:nilnil // sockets, devices: not part of a workspace
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return &SandboxFile{Path: rel, SHA256: hex.EncodeToString(sum[:]), Size: info.Size()}, nil
}

// Close implements SandboxSession: wipes the workspace. Safe to call twice.
func (s *fakeSandboxSession) Close(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if err := os.RemoveAll(s.dir); err != nil {
		return fmt.Errorf("wiping fake workspace: %w", err)
	}
	return nil
}
