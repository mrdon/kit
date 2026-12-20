package runner

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/sourcegraph/jsonrpc2"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// File access from outside the sandbox is the delicate part: the runner
// reads and writes the session directory as itself, on the host, and the
// code in the sandbox controls what is in that directory. A symlink there
// pointing at the runner's key must not be followed. Every access goes
// through os.Root, which refuses any path that leaves the directory,
// through a symlink or otherwise, and only regular files are opened.

func rpcErr(code int64, msg string) *jsonrpc2.Error {
	return &jsonrpc2.Error{Code: code, Message: msg}
}

// fileErr turns an os error into the protocol's error.
func fileErr(err error) *jsonrpc2.Error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return rpcErr(proto.CodeNotFound, "no such file")
	case errors.Is(err, errNotRegular), errors.Is(err, syscall.ELOOP), strings.Contains(err.Error(), "path escapes"):
		// Only these are about the path itself. Kit adds "path must be
		// relative and stay inside /workspace" to a bad-path error, which
		// is the wrong thing to say about a full disk or a directory the
		// sandbox made unwritable.
		return rpcErr(proto.CodeBadPath, "cannot open that path: "+err.Error())
	}
	return rpcErr(jsonrpc2.CodeInternalError, "cannot open that file: "+err.Error())
}

var errNotRegular = errors.New("not a regular file")

// openRegular opens rel inside root and insists on a regular file.
// O_NONBLOCK keeps a FIFO planted by the sandbox from hanging the runner.
func openRegular(root *os.Root, rel string, flag int, perm os.FileMode) (*os.File, os.FileInfo, error) {
	f, err := root.OpenFile(rel, flag|syscall.O_NONBLOCK, perm)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, errNotRegular
	}
	return f, fi, nil
}

func readFile(dir, p string) (*proto.ReadResult, *jsonrpc2.Error) {
	rel, err := proto.CleanRelPath(p)
	if err != nil {
		return nil, rpcErr(proto.CodeBadPath, err.Error())
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, rpcErr(proto.CodeNoSession, "session directory is gone")
	}
	defer root.Close()
	f, fi, err := openRegular(root, rel, os.O_RDONLY, 0)
	if err != nil {
		return nil, fileErr(err)
	}
	defer f.Close()
	if fi.Size() > proto.MaxFileBytes {
		return nil, rpcErr(proto.CodeTooLarge, "file is over the 25 MB cap")
	}
	data, err := io.ReadAll(io.LimitReader(f, proto.MaxFileBytes+1))
	if err != nil {
		return nil, fileErr(err)
	}
	if len(data) > proto.MaxFileBytes {
		return nil, rpcErr(proto.CodeTooLarge, "file is over the 25 MB cap")
	}
	return &proto.ReadResult{Data: base64.StdEncoding.EncodeToString(data)}, nil
}

func writeFile(dir, p, b64 string) *jsonrpc2.Error {
	rel, err := proto.CleanRelPath(p)
	if err != nil {
		return rpcErr(proto.CodeBadPath, err.Error())
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return rpcErr(jsonrpc2.CodeInvalidParams, "data is not base64")
	}
	if len(data) > proto.MaxFileBytes {
		return rpcErr(proto.CodeTooLarge, "file is over the 25 MB cap")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return rpcErr(proto.CodeNoSession, "session directory is gone")
	}
	defer root.Close()
	if parent := path.Dir(rel); parent != "." {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return fileErr(err)
		}
	}
	f, _, err := openRegular(root, rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fileErr(err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fileErr(err)
	}
	if err := f.Close(); err != nil {
		return fileErr(err)
	}
	return nil
}

// hashCache remembers the hashes of a session's files between listings,
// keyed by path and checked against size, inode, mtime and ctime. ctime
// cannot be set from inside the sandbox, so a file that changed is
// always hashed again.
type hashCache struct {
	mu sync.Mutex
	m  map[string]hashed
}

type hashed struct {
	size, ino, mtime, ctime int64
	sum                     string
}

func statKey(fi os.FileInfo) hashed {
	k := hashed{size: fi.Size(), mtime: fi.ModTime().UnixNano()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		k.ino = int64(st.Ino) //nolint:gosec // an identity, not arithmetic
		k.ctime = st.Ctim.Nano()
	}
	return k
}

func (c *hashCache) get(p string, k hashed) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	got, ok := c.m[p]
	k.sum = got.sum
	return got.sum, ok && got == k
}

func (c *hashCache) put(p string, k hashed) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) > 4*proto.MaxListedFiles {
		c.m = map[string]hashed{}
	}
	c.m[p] = k
}

// listing is one changed_files walk in progress.
type listing struct {
	ctx    context.Context
	root   *os.Root
	cache  *hashCache
	res    *proto.ChangedFilesResult
	hashed int64 // bytes read to hash so far
}

// changedFiles lists regular files (with their sha256) and symlinks (flagged,
// never followed) under dir. Anything else, a FIFO or a socket, is skipped.
// A file over MaxFileBytes is listed with its size and no hash: it cannot
// be fetched, and hashing it is how a sandbox would make the runner read
// gigabytes. The walk is breadth-first and sorted, and stops (Truncated)
// at MaxListedFiles entries or MaxListedHashBytes of hashing, so a
// workspace with a virtualenv in it still yields its top-level files.
// ctx ends the walk, mid-file if need be.
func changedFiles(ctx context.Context, sessionDir, dir string, cache *hashCache) (*proto.ChangedFilesResult, *jsonrpc2.Error) {
	rel, err := proto.CleanRelPath(dir)
	if err != nil {
		return nil, rpcErr(proto.CodeBadPath, err.Error())
	}
	root, err := os.OpenRoot(sessionDir)
	if err != nil {
		return nil, rpcErr(proto.CodeNoSession, "session directory is gone")
	}
	defer root.Close()
	l := &listing{ctx: ctx, root: root, cache: cache, res: &proto.ChangedFilesResult{Files: []proto.FileInfo{}}}
	if fi, err := root.Lstat(rel); err != nil || !fi.IsDir() {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fileErr(err)
		}
		return l.res, nil
	}
	type level struct {
		dir   string
		depth int
	}
	for queue := []level{{rel, 0}}; len(queue) > 0 && !l.res.Truncated; queue = queue[1:] {
		if ctx.Err() != nil {
			return nil, rpcErr(proto.CodeNoSession, "listing stopped: the session closed or the request was cancelled")
		}
		at := queue[0]
		for _, sub := range l.listDir(at.dir) {
			if at.depth+1 < maxWalkDepth {
				queue = append(queue, level{sub, at.depth + 1})
			}
		}
	}
	if ctx.Err() != nil {
		return nil, rpcErr(proto.CodeNoSession, "listing stopped: the session closed or the request was cancelled")
	}
	return l.res, nil
}

// listDir adds one directory's files to the listing and returns its
// subdirectories. An unreadable directory is skipped, not fatal.
func (l *listing) listDir(dir string) (subdirs []string) {
	entries, err := fs.ReadDir(l.root.FS(), dir) // sorted by name
	if err != nil {
		return nil
	}
	for _, d := range entries {
		p := path.Join(dir, d.Name())
		if d.IsDir() {
			subdirs = append(subdirs, p)
			continue
		}
		if l.ctx.Err() != nil {
			return nil
		}
		if len(l.res.Files) >= proto.MaxListedFiles {
			l.res.Truncated = true
			return nil
		}
		info, ok := l.entry(p, d)
		if l.res.Truncated {
			return nil
		}
		if ok {
			l.res.Files = append(l.res.Files, info)
		}
	}
	return subdirs
}

// entry describes one file. A name that is not valid UTF-8 cannot
// travel in JSON or be named in a later read, so it is reported as it
// would be quoted, flagged BadName, and not hashed.
func (l *listing) entry(p string, d fs.DirEntry) (proto.FileInfo, bool) {
	symlink := d.Type()&fs.ModeSymlink != 0
	if !symlink && !d.Type().IsRegular() {
		return proto.FileInfo{}, false
	}
	if !utf8.ValidString(p) || len(p) > proto.MaxPathBytes {
		quoted := strconv.QuoteToASCII(p)
		quoted = quoted[1 : len(quoted)-1]
		if len(quoted) > proto.MaxPathBytes {
			quoted = quoted[:proto.MaxPathBytes]
		}
		info := proto.FileInfo{Path: quoted, BadName: true, Symlink: symlink}
		if fi, err := d.Info(); err == nil && !symlink {
			info.Size = fi.Size()
		}
		return info, true
	}
	if symlink {
		return proto.FileInfo{Path: p, Symlink: true}, true
	}
	f, fi, err := openRegular(l.root, p, os.O_RDONLY, 0)
	if err != nil {
		return proto.FileInfo{}, false
	}
	defer f.Close()
	if fi.Size() > proto.MaxFileBytes {
		return proto.FileInfo{Path: p, Size: fi.Size(), Oversize: true}, true
	}
	key := statKey(fi)
	if sum, ok := l.cache.get(p, key); ok {
		return proto.FileInfo{Path: p, SHA256: sum, Size: fi.Size()}, true
	}
	if l.hashed+fi.Size() > proto.MaxListedHashBytes {
		l.res.Truncated = true
		return proto.FileInfo{}, false
	}
	// The file can grow while it is read; never hash past the cap.
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(ctxReader{l.ctx, f}, proto.MaxFileBytes+1))
	l.hashed += n
	if err != nil {
		return proto.FileInfo{}, false
	}
	if n > proto.MaxFileBytes {
		return proto.FileInfo{Path: p, Size: n, Oversize: true}, true
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if n == fi.Size() {
		key.sum = sum
		l.cache.put(p, key)
	}
	return proto.FileInfo{Path: p, SHA256: sum, Size: n}, true
}

// ctxReader fails reads once ctx is done, so a long hash stops promptly.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
