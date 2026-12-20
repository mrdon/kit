package filestore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	maxPathBytes    = 512
	maxSegmentBytes = 255
	// MaxNewPathBytes is the longest path a new file may be given. It is
	// shorter than what the store holds so that a conflict copy,
	// "<path>.conflict-<run>", always has room for its suffix.
	MaxNewPathBytes = 480
	// maxConflictSuffix is the longest suffix ConflictPath accepts.
	maxConflictSuffix = maxPathBytes - MaxNewPathBytes
)

// CleanPath validates a file's path within its scope and returns it in
// canonical form: relative, slash-separated, with no empty, "." or ".."
// segment. It never rewrites a path into a different one; anything odd is
// refused.
func CleanPath(p string) (string, error) {
	switch {
	case p == "":
		return "", errors.New("path is empty")
	case len(p) > maxPathBytes:
		return "", fmt.Errorf("path is longer than %d bytes", maxPathBytes)
	case !utf8.ValidString(p):
		return "", errors.New("path is not valid UTF-8")
	case strings.HasPrefix(p, "/"):
		return "", errors.New("path must be relative, not absolute")
	case strings.ContainsRune(p, '\\'):
		return "", errors.New("path must use forward slashes")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("path contains a control character")
		}
	}
	for seg := range strings.SplitSeq(p, "/") {
		switch {
		case seg == "":
			return "", errors.New("path has an empty segment")
		case seg == "." || seg == "..":
			return "", fmt.Errorf("path may not contain %q", seg)
		case len(seg) > maxSegmentBytes:
			return "", errors.New("a path segment is too long")
		}
	}
	return p, nil
}

// ConflictPath is where the loser of two saves to path goes: the same
// path with suffix on its name. The name is cut short when the suffix
// would take it past what a name or a path may be, so the result is
// always a path the store can hold and CleanPath accepts.
func ConflictPath(path, suffix string) (string, error) {
	if suffix == "" || len(suffix) > maxConflictSuffix || strings.Contains(suffix, "/") {
		return "", errors.New("conflict suffix is not usable")
	}
	dir, name := "", path
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		dir, name = path[:i+1], path[i+1:]
	}
	room := min(maxSegmentBytes, maxPathBytes-len(dir)) - len(suffix)
	if room < 1 {
		return "", errors.New("path is too long to save a conflict copy beside it")
	}
	if len(name) > room {
		name = name[:room]
		for !utf8.ValidString(name) { // do not cut a character in half
			name = name[:len(name)-1]
		}
		if name == "" {
			return "", errors.New("path is too long to save a conflict copy beside it")
		}
	}
	return CleanPath(dir + name + suffix)
}

// ErrPathClash is returned for a save that would make one path both a
// file and a folder in its scope: "x" where "x/y" exists, or the
// reverse. Both can be rows in a table, but not files on a disk, and
// kept files are copied onto one for every agent run that can see them.
var ErrPathClash = errors.New("path clashes with another kept file")

// checkClash refuses a new path that an existing live path is a folder
// of, or that is a folder of an existing live path. The caller holds the
// scope's lock.
func checkClash(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, sc Scope, path string) error {
	var ancestors []string
	for i := range len(path) {
		if path[i] == '/' {
			ancestors = append(ancestors, path[:i])
		}
	}
	var other string
	err := tx.QueryRow(ctx, `
		SELECT f.path FROM files f
		WHERE f.tenant_id = $1 AND`+scopeMatch+` AND f.deleted_at IS NULL
		  AND (f.path = ANY($5::text[]) OR starts_with(f.path, $6))
		LIMIT 1`, tenantID, sc.Kind, sc.ID, sc.SubjectUserID, ancestors, path+"/").Scan(&other)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking for a path clash: %w", err)
	}
	if len(other) > len(path) {
		return fmt.Errorf("%w: %q would be a file, but it is already a folder (it holds %q)", ErrPathClash, path, other)
	}
	return fmt.Errorf("%w: %q is already a file, so nothing can be kept under it", ErrPathClash, other)
}

// lockScope serializes saves in one scope for the length of a
// transaction, so two saves cannot create clashing paths at once.
func lockScope(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, sc Scope) error {
	key := tenantID.String() + "/" + string(sc.Kind) + "/" + sc.ID.String()
	if sc.SubjectUserID != nil {
		key += "/" + sc.SubjectUserID.String()
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
		return fmt.Errorf("locking kept-file scope: %w", err)
	}
	return nil
}
