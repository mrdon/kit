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
	if errors.Is(err, fs.ErrNotExist) {
		return rpcErr(proto.CodeNotFound, "no such file")
	}
	return rpcErr(proto.CodeBadPath, "cannot open that path: "+err.Error())
}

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
		return nil, nil, errors.New("not a regular file")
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

// changedFiles lists regular files (with their sha256) and symlinks (flagged,
// never followed) under dir. Anything else, a FIFO or a socket, is skipped.
// A file over MaxFileBytes is listed with its size and no hash: it cannot
// be fetched, and hashing it is how a sandbox would make the runner read
// gigabytes. ctx ends the walk, mid-file if need be.
func changedFiles(ctx context.Context, sessionDir, dir string) (*proto.ChangedFilesResult, *jsonrpc2.Error) {
	rel, err := proto.CleanRelPath(dir)
	if err != nil {
		return nil, rpcErr(proto.CodeBadPath, err.Error())
	}
	root, err := os.OpenRoot(sessionDir)
	if err != nil {
		return nil, rpcErr(proto.CodeNoSession, "session directory is gone")
	}
	defer root.Close()
	res := &proto.ChangedFilesResult{Files: []proto.FileInfo{}}
	if fi, err := root.Lstat(rel); err != nil || !fi.IsDir() {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fileErr(err)
		}
		return res, nil
	}
	walkErr := fs.WalkDir(root.FS(), rel, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // an unreadable entry is skipped, not fatal
		}
		if len(res.Files) >= proto.MaxListedFiles {
			return errTooMany
		}
		if info, ok := listEntry(ctx, root, p, d); ok {
			res.Files = append(res.Files, info)
		}
		return ctx.Err()
	})
	switch {
	case errors.Is(walkErr, errTooMany):
		return nil, rpcErr(proto.CodeTooLarge, "more than 5000 files under that directory")
	case ctx.Err() != nil:
		return nil, rpcErr(proto.CodeNoSession, "listing stopped: the session closed or the request was cancelled")
	case walkErr != nil:
		return nil, fileErr(walkErr)
	}
	return res, nil
}

var errTooMany = errors.New("too many files")

// listEntry describes one file. A name that is not valid UTF-8 cannot
// travel in JSON or be named in a later read, so it is reported as it
// would be quoted, flagged BadName, and not hashed.
func listEntry(ctx context.Context, root *os.Root, p string, d fs.DirEntry) (proto.FileInfo, bool) {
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
	f, fi, err := openRegular(root, p, os.O_RDONLY, 0)
	if err != nil {
		return proto.FileInfo{}, false
	}
	defer f.Close()
	if fi.Size() > proto.MaxFileBytes {
		return proto.FileInfo{Path: p, Size: fi.Size(), Oversize: true}, true
	}
	// The file can grow while it is read; never hash past the cap.
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(ctxReader{ctx, f}, proto.MaxFileBytes+1))
	if err != nil {
		return proto.FileInfo{}, false
	}
	if n > proto.MaxFileBytes {
		return proto.FileInfo{Path: p, Size: n, Oversize: true}, true
	}
	return proto.FileInfo{Path: p, SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}, true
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
