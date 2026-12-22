package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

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

// maxRunnerText is how much of a runner's error message Kit passes on.
const maxRunnerText = 300

// runnerText makes a string a runner chose safe to show: one line, no
// control or escape characters, and short.
func runnerText(s string) string {
	if len(s) > 4*maxRunnerText {
		s = s[:4*maxRunnerText]
	}
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == utf8.RuneError:
			return -1
		}
		return r
	}, s)
	if len(s) > maxRunnerText {
		s = strings.ToValidUTF8(s[:maxRunnerText], "") + "..."
	}
	return s
}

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
	err = s.call(ctx, true, proto.MethodRead, proto.ReadParams{SessionID: s.id.String(), Path: rel}, &res)
	if err != nil {
		return nil, fmt.Errorf("reading %q: %w", path, err)
	}
	return decodeRead(path, res.Data)
}

// decodeRead checks and decodes the file a runner sent back.
func decodeRead(path, encoded string) ([]byte, error) {
	if base64.StdEncoding.DecodedLen(len(encoded)) > proto.MaxFileBytes+3 {
		return nil, fmt.Errorf("reading %q: file is over the 25 MB cap: %w", path, errBadAnswer)
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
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
	err = s.callOnce(ctx, false, proto.MethodWrite, proto.WriteParams{
		SessionID: s.id.String(), Path: rel, Data: base64.StdEncoding.EncodeToString(data),
	}, nil, uuid.NewString())
	if err != nil {
		return fmt.Errorf("writing %q: %w", path, err)
	}
	return nil
}

// ChangedFiles lists the files under dir. A file over the 25 MB cap is
// listed as Oversize, with its size and an empty SHA256: it exists but
// cannot be read out. A file whose name is not valid UTF-8 cannot be named
// in a read at all; it is listed as Unsyncable, its Path a printable
// rendering for messages only.
func (s *session) ChangedFiles(ctx context.Context, dir string) ([]agents.SandboxFile, error) {
	files, truncated, err := s.listChanged(ctx, dir)
	if err != nil {
		return nil, err
	}
	out := make([]agents.SandboxFile, 0, len(files))
	for _, f := range files {
		out = append(out, agents.SandboxFile{
			Path: f.Path, SHA256: f.SHA256, Size: f.Size, Symlink: f.Symlink,
			Oversize: f.Oversize, Unsyncable: f.BadName,
		})
	}
	if truncated && len(out) > 0 {
		out[len(out)-1].More = true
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
	files, _, err := s.listChanged(ctx, dir)
	return files, err
}

// listChanged asks the runner for the listing and validates it.
// truncated means the runner stopped early (too many files, or too much
// to hash): what came back is the first part, and there is more.
func (s *session) listChanged(ctx context.Context, dir string) (files []proto.FileInfo, truncated bool, err error) {
	rel, err := proto.CleanRelPath(dir)
	if err != nil {
		return nil, false, fmt.Errorf("listing %q: %w", dir, err)
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	var res proto.ChangedFilesResult
	id := uuid.NewString()
	err = s.callOnce(ctx, true, proto.MethodChangedFiles, proto.ChangedFilesParams{SessionID: s.id.String(), Dir: rel}, &res, id)
	if err != nil {
		if _, conn, _ := s.link(); ctx.Err() != nil && conn != nil {
			// Kit has stopped waiting: tell the runner to stop hashing.
			nctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			_ = conn.Notify(nctx, proto.MethodCancel, proto.CancelParams{ID: id})
			stop()
		}
		return nil, false, fmt.Errorf("listing %q: %w", dir, err)
	}
	if len(res.Files) > proto.MaxListedFiles {
		// A runner that ignores the cap is cut to it, not trusted past it.
		res.Files, res.Truncated = res.Files[:proto.MaxListedFiles], true
	}
	for i := range res.Files {
		if err := checkListed(rel, &res.Files[i]); err != nil {
			return nil, false, fmt.Errorf("listing %q: %w: %w", dir, err, errBadAnswer)
		}
	}
	return res.Files, res.Truncated, nil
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
