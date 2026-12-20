package runner

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

const (
	defaultTTL = 30 * time.Minute
	maxTTL     = 4 * time.Hour
)

// session is one live workspace: a directory on the host bound at
// /workspace, and the root it runs on. State is keyed by the session id
// Kit chose, and it outlives any one connection: a dropped socket does not
// end a session, only close or its TTL does.
type session struct {
	id     string
	dir    string // host directory bound at /workspace
	mode   RootMode
	rootfs string // unpacked image, for RootImage
	image  string
	limits proto.Limits

	// execMu serializes commands, so the limits on one command's scope
	// are the limits on the session.
	execMu sync.Mutex
	// ctx ends when the session closes, killing a running command.
	ctx    context.Context
	cancel context.CancelFunc
	timer  *time.Timer
	seq    atomic.Int64
	// hashes saves re-hashing unchanged files on every listing.
	hashes hashCache
}

// manager owns the sessions.
type manager struct {
	root     string // <state>/sessions
	bw       *bwrapper
	images   *imageCache
	hostRoot bool
	log      *slog.Logger
	// diskFloor and inodeFloor are the free space and free inodes under
	// which commands are killed; maxEntries caps the files in a session.
	diskFloor  int64
	inodeFloor int64
	maxEntries int64

	mu       sync.Mutex
	max      int
	sessions map[string]*session
	// onClose is told the id of each session that ends.
	onClose func(id string)
}

func newManager(stateDir string, bw *bwrapper, images *imageCache, hostRoot bool, log *slog.Logger) (*manager, error) {
	m := &manager{
		root: filepath.Join(stateDir, "sessions"), bw: bw, images: images,
		hostRoot: hostRoot, log: log, max: 1, sessions: map[string]*session{},
		diskFloor: diskFloor, inodeFloor: inodeFloor, maxEntries: defaultMaxEntries,
	}
	// Sessions do not survive a runner restart; whatever a previous
	// process left behind is wiped before anything new starts.
	if err := wipe(m.root); err != nil {
		return nil, fmt.Errorf("clearing old sessions: %w", err)
	}
	if err := os.MkdirAll(m.root, 0o700); err != nil {
		return nil, fmt.Errorf("creating sessions directory: %w", err)
	}
	return m, nil
}

func (m *manager) setMax(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > 0 {
		m.max = n
	}
}

func (m *manager) ids() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		out = append(out, id)
	}
	return out
}

func (m *manager) get(id string) (*session, *jsonrpc2.Error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, rpcErr(proto.CodeNoSession, "no such session")
	}
	return s, nil
}

// open creates a session. The slot is taken before the image is fetched,
// so two opens racing for the last slot cannot both win.
func (m *manager) open(ctx context.Context, p proto.SessionOpenParams) (*proto.SessionOpenResult, *jsonrpc2.Error) {
	// The id becomes a directory name, so only the canonical spelling.
	if !proto.CanonicalUUID(p.SessionID) {
		return nil, rpcErr(jsonrpc2.CodeInvalidParams, "session_id must be a UUID in canonical form")
	}
	s := &session{id: p.SessionID, dir: filepath.Join(m.root, p.SessionID), limits: p.Limits, mode: RootHost}
	s.ctx, s.cancel = context.WithCancel(context.Background())

	m.mu.Lock()
	if _, dup := m.sessions[s.id]; dup {
		m.mu.Unlock()
		return nil, rpcErr(jsonrpc2.CodeInvalidParams, "session already open")
	}
	if len(m.sessions) >= m.max {
		m.mu.Unlock()
		return nil, rpcErr(proto.CodeBusy, "busy")
	}
	m.sessions[s.id] = s
	m.mu.Unlock()

	// prepare holds execMu, which close takes before it wipes: a close
	// that arrives while the image downloads waits, then removes what
	// prepare made, instead of wiping first and having prepare recreate
	// the directory behind it.
	s.execMu.Lock()
	rerr := m.prepare(ctx, s, p)
	s.execMu.Unlock()
	if rerr != nil {
		m.close(s.id)
		return nil, rerr
	}
	m.mu.Lock()
	if m.sessions[s.id] != s {
		m.mu.Unlock()
		return nil, rpcErr(proto.CodeNoSession, "session was closed while it was opening")
	}
	s.timer = time.AfterFunc(clampTTL(p.TTLSeconds), func() {
		m.log.Info("session reached its TTL", "session", s.id)
		m.close(s.id)
	})
	m.mu.Unlock()
	return &proto.SessionOpenResult{RootMode: string(s.mode), Image: s.image}, nil
}

func (m *manager) prepare(ctx context.Context, s *session, p proto.SessionOpenParams) *jsonrpc2.Error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(s.ctx, stop)() // a close stops an image download
	if !m.hostRoot {
		if p.Image == "" {
			return rpcErr(proto.CodeSandboxFailure, "Kit named no sandbox image, and this runner was not started with --host-root")
		}
		rootfs, err := m.images.root(ctx, p.Image, p.ImageSHA256)
		if err != nil {
			return rpcErr(proto.CodeSandboxFailure, "preparing sandbox image: "+err.Error())
		}
		s.mode, s.rootfs, s.image = RootImage, rootfs, p.Image
	}
	if s.ctx.Err() != nil {
		return rpcErr(proto.CodeNoSession, "session was closed while it was opening")
	}
	for _, sub := range []string{"tmp", "keep"} {
		if err := os.MkdirAll(filepath.Join(s.dir, sub), 0o755); err != nil {
			return rpcErr(proto.CodeSandboxFailure, "creating session directory: "+err.Error())
		}
	}
	return nil
}

// close ends a session: kills a running command, waits for it, and wipes
// the directory. Closing an unknown session is not an error.
func (m *manager) close(id string) {
	m.mu.Lock()
	s, ok := m.sessions[id]
	delete(m.sessions, id)
	if ok && s.timer != nil {
		s.timer.Stop()
	}
	m.mu.Unlock()
	if !ok {
		return
	}
	s.cancel()
	s.execMu.Lock()
	defer s.execMu.Unlock()
	if m.onClose != nil {
		m.onClose(id)
	}
	if err := wipe(s.dir); err != nil {
		m.log.Error("wiping session directory", "session", id, "error", err)
	}
}

func (m *manager) closeAll() {
	for _, id := range m.ids() {
		m.close(id)
	}
}

// exec runs one command in the session's sandbox. ctx is the caller's
// cancel; the session closing also stops it.
func (m *manager) exec(ctx context.Context, s *session, cmdline string, timeout time.Duration, out outputFunc) (proto.ExecResult, *jsonrpc2.Error) {
	s.execMu.Lock()
	defer s.execMu.Unlock()
	if s.ctx.Err() != nil {
		return proto.ExecResult{}, rpcErr(proto.CodeNoSession, "session closed")
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-s.ctx.Done():
			stop()
		case <-ctx.Done():
		}
	}()
	// A session already over budget runs nothing more: the command that
	// took it there was told, and running another only digs deeper.
	disk := m.diskWatch(s)
	if over := disk.overBudget(0); over != "" {
		return proto.ExecResult{ExitCode: 126, OverDisk: true, Stderr: disk.note("not run", over)}, nil
	}
	unit := fmt.Sprintf("kit-sbx-%s-%d", s.id[:8], s.seq.Add(1))
	cmd, err := m.bw.command(unit, s.limits, m.bw.options(s.mode, s.rootfs, s.dir), cmdline)
	if err != nil {
		return proto.ExecResult{}, rpcErr(proto.CodeSandboxFailure, err.Error())
	}
	res, err := runSandboxed(ctx, cmd, timeout, disk, out)
	if err != nil {
		return proto.ExecResult{}, rpcErr(proto.CodeSandboxFailure, err.Error())
	}
	return res, nil
}

// diskWatch is the session's disk budget, as the exec watcher holds it.
func (m *manager) diskWatch(s *session) diskWatch {
	mb := withDefaults(s.limits).DiskMB
	return diskWatch{
		dir: s.dir, budget: int64(mb) << 20, maxEntries: m.maxEntries,
		floor: m.diskFloor, inodeFloor: m.inodeFloor, mb: mb, held: heldBytes,
	}
}

// roomFor reports whether n more bytes fit in the session's budget.
func (m *manager) roomFor(s *session, n int) bool {
	return m.diskWatch(s).overBudget(int64(n)) == ""
}

func clampTTL(seconds int) time.Duration {
	d := time.Duration(seconds) * time.Second
	if d <= 0 {
		return defaultTTL
	}
	return min(d, maxTTL)
}

// wipe removes a directory tree. Code in the sandbox can chmod its own
// directories unreadable, so when removal fails the directories are made
// owner-accessible and it is tried again.
func wipe(dir string) error {
	var err error
	for range 8 {
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
		openUp(dir)
	}
	return err
}

// openUp gives the owner access to every directory under dir. dir itself
// is a path the runner made and the sandbox cannot replace; everything
// under it goes through os.Root, so a symlink planted there is never
// followed to chmod something of the runner's.
func openUp(dir string) {
	_ = os.Chmod(dir, 0o700)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	openUpRoot(root, 0)
}

func openUpRoot(root *os.Root, depth int) {
	entries, err := readRoot(root)
	if err != nil || depth >= maxWalkDepth {
		return
	}
	for _, e := range entries {
		info, err := root.Lstat(e.Name())
		if err != nil || !info.IsDir() {
			continue
		}
		_ = root.Chmod(e.Name(), 0o700)
		if sub, err := openSubRoot(root, e.Name(), info); err == nil {
			openUpRoot(sub, depth+1)
			sub.Close()
		}
	}
}
