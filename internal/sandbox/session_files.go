package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox/proto"
)

// What a runner answers is checked here before it reaches a caller. The
// runner enforces the same caps on its side; Kit does not take its word
// for it, because the runner is the tenant's machine.

// errBadAnswer marks an answer that breaks the protocol.
var errBadAnswer = errors.New("the runner sent an answer that breaks the protocol")

// outputSlack is room for the notes a runner appends to capped output.
const outputSlack = 512

// clipOutput holds one output stream to the protocol's cap.
func clipOutput(s string) string {
	if len(s) > proto.MaxOutputBytes+outputSlack {
		return strings.ToValidUTF8(s[:proto.MaxOutputBytes], "") + "\n[output clipped by Kit: the runner sent more than the protocol allows]\n"
	}
	return s
}

func (s *session) ReadFile(ctx context.Context, path string) ([]byte, error) {
	rel, err := proto.CleanRelPath(path)
	if err != nil {
		return nil, fmt.Errorf("reading %q: %w", path, err)
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	var res proto.ReadResult
	s.lr.bigReplies.Add(1)
	err = s.call(ctx, proto.MethodRead, proto.ReadParams{SessionID: s.id.String(), Path: rel}, &res)
	s.lr.bigReplies.Add(-1)
	if err != nil {
		return nil, fmt.Errorf("reading %q: %w", path, err)
	}
	if base64.StdEncoding.DecodedLen(len(res.Data)) > proto.MaxFileBytes+3 {
		return nil, fmt.Errorf("reading %q: file is over the 25 MB cap: %w", path, errBadAnswer)
	}
	data, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		return nil, fmt.Errorf("reading %q: bad data: %w", path, errBadAnswer)
	}
	if len(data) > proto.MaxFileBytes {
		return nil, fmt.Errorf("reading %q: file is over the 25 MB cap: %w", path, errBadAnswer)
	}
	return data, nil
}

func (s *session) WriteFile(ctx context.Context, path string, data []byte) error {
	rel, err := proto.CleanRelPath(path)
	if err != nil {
		return fmt.Errorf("writing %q: %w", path, err)
	}
	if len(data) > proto.MaxFileBytes {
		return fmt.Errorf("writing %q: file is over the 25 MB cap", path)
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	err = s.call(ctx, proto.MethodWrite, proto.WriteParams{
		SessionID: s.id.String(), Path: rel, Data: base64.StdEncoding.EncodeToString(data),
	}, nil)
	if err != nil {
		return fmt.Errorf("writing %q: %w", path, err)
	}
	return nil
}

// ChangedFiles lists the files under dir. A file over the 25 MB cap is
// listed with its size and an empty SHA256: it exists but cannot be read
// out. A file whose name is not valid UTF-8 cannot be named in a read at
// all, so it is left out of this list (and logged); ChangedFilesDetailed
// reports both kinds explicitly.
func (s *session) ChangedFiles(ctx context.Context, dir string) ([]agents.SandboxFile, error) {
	files, err := s.ChangedFilesDetailed(ctx, dir)
	if err != nil {
		return nil, err
	}
	out := make([]agents.SandboxFile, 0, len(files))
	skipped := 0
	for _, f := range files {
		if f.BadName {
			skipped++
			continue
		}
		out = append(out, agents.SandboxFile{Path: f.Path, SHA256: f.SHA256, Size: f.Size, Symlink: f.Symlink})
	}
	if skipped > 0 {
		slog.Warn("sandbox files with unusable names were left out of a listing",
			"session", s.id, "tenant_id", s.tenantID, "count", skipped)
	}
	return out, nil
}

// DetailedSession is implemented by this package's sessions, for callers
// that need to tell a user which files could not be synced and why.
type DetailedSession interface {
	ChangedFilesDetailed(ctx context.Context, dir string) ([]proto.FileInfo, error)
}

// ChangedFilesDetailed is ChangedFiles with the two flags the agents.
// SandboxFile type has no room for: Oversize and BadName (see
// proto.FileInfo). Every entry has been validated.
func (s *session) ChangedFilesDetailed(ctx context.Context, dir string) ([]proto.FileInfo, error) {
	rel, err := proto.CleanRelPath(dir)
	if err != nil {
		return nil, fmt.Errorf("listing %q: %w", dir, err)
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	var res proto.ChangedFilesResult
	s.lr.bigReplies.Add(1)
	err = s.call(ctx, proto.MethodChangedFiles, proto.ChangedFilesParams{SessionID: s.id.String(), Dir: rel}, &res, newReqID())
	s.lr.bigReplies.Add(-1)
	if err != nil {
		return nil, fmt.Errorf("listing %q: %w", dir, err)
	}
	if len(res.Files) > proto.MaxListedFiles {
		return nil, fmt.Errorf("listing %q: more than %d files: %w", dir, proto.MaxListedFiles, errBadAnswer)
	}
	for i := range res.Files {
		if err := checkListed(rel, &res.Files[i]); err != nil {
			return nil, fmt.Errorf("listing %q: %w: %w", dir, err, errBadAnswer)
		}
	}
	return res.Files, nil
}

// checkListed validates one listing entry and normalizes it, so no caller
// sees a combination the protocol does not allow.
func checkListed(dir string, f *proto.FileInfo) error {
	if f.Size < 0 {
		return errors.New("negative file size")
	}
	if f.BadName {
		// Not a path: a printable rendering of a name that cannot be one.
		if len(f.Path) > proto.MaxPathBytes || strings.ContainsFunc(f.Path, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
			return errors.New("unprintable name")
		}
		f.SHA256 = ""
		return nil
	}
	if !proto.ValidListedPath(dir, f.Path) {
		return errors.New("a path outside the listed directory")
	}
	switch {
	case f.Symlink:
		f.SHA256, f.Size, f.Oversize = "", 0, false
	case f.Oversize || f.Size > proto.MaxFileBytes:
		f.SHA256, f.Oversize = "", true
	default:
		if raw, err := hex.DecodeString(f.SHA256); err != nil || len(raw) != 32 || strings.ToLower(f.SHA256) != f.SHA256 {
			return errors.New("a malformed sha256")
		}
	}
	return nil
}
