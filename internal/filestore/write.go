package filestore

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// WriteInput is one save of a file's bytes.
type WriteInput struct {
	TenantID uuid.UUID
	Scope    Scope
	Path     string // already through CleanPath
	Data     []byte
	// Note replaces the file's note when non-nil.
	Note *string
	// RunID is the agent run saving the file; nil when a person does.
	RunID     *uuid.UUID
	CreatedBy *uuid.UUID

	// CheckBase turns on the two-writers check: the save goes through
	// only if the file's current version is still BaseVersionID (nil
	// meaning "there was no file"). If it moved, or was deleted, the
	// bytes are saved beside it at ConflictPath(Path, ConflictSuffix)
	// instead, so nothing is overwritten or brought back silently, and
	// nothing is lost.
	CheckBase      bool
	BaseVersionID  *uuid.UUID
	ConflictSuffix string
}

// WriteResult says what a save did.
type WriteResult struct {
	File *File
	// Created is true when the save made a new file (or revived a deleted
	// one) rather than adding a version to a live one.
	Created bool
	// Unchanged is true when the file already held exactly these bytes:
	// no version was added.
	Unchanged bool
	// Conflict is true when the file had moved since BaseVersionID and
	// the bytes went to File.Path, the conflict path beside it (see
	// ConflictPath).
	Conflict bool
	// Deleted is set with Conflict when the file had not moved but been
	// deleted since the run read it.
	Deleted bool
}

// Write saves bytes as the new current version of a file, creating the
// file if the path is free. The blob is stored first; a blob left with no
// version by a failed save is removed by pruning.
func (s *Store) Write(ctx context.Context, in WriteInput) (*WriteResult, error) {
	if len(in.Data) > MaxFileBytes {
		return nil, fmt.Errorf("file is over the %d MB cap", MaxFileBytes>>20)
	}
	if in.Note != nil {
		note := CleanNote(*in.Note)
		in.Note = &note
	}
	for attempt := 0; ; attempt++ {
		sum, err := s.blobs.Put(ctx, in.TenantID, in.Data)
		if err != nil {
			return nil, err
		}
		res, err := s.writeTx(ctx, in, sum)
		// 23505: two saves raced to create the same path; the loser
		// goes round again and finds the winner's file. 23503: the blob
		// was pruned between Put and the version that points at it;
		// store it again.
		var pgErr *pgconn.PgError
		if err != nil && attempt < 2 && errors.As(err, &pgErr) && (pgErr.Code == "23505" || pgErr.Code == "23503") {
			continue
		}
		return res, err
	}
}

func (s *Store) writeTx(ctx context.Context, in WriteInput, sum string) (*WriteResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("saving kept file: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockScope(ctx, tx, in.TenantID, in.Scope); err != nil {
		return nil, err
	}
	res := &WriteResult{}
	f, path, err := target(ctx, tx, in, sum, res)
	if err != nil {
		return nil, err
	}
	if f != nil && f.SHA256 == sum && f.CurrentVersionID != nil {
		res.Unchanged = true
		if in.Note != nil && *in.Note != f.Note {
			if _, err := tx.Exec(ctx, `UPDATE files SET note = $3, note_by = $4, note_at = now(), updated_at = now()
				WHERE tenant_id = $1 AND id = $2`, in.TenantID, f.ID, *in.Note, in.CreatedBy); err != nil {
				return nil, fmt.Errorf("setting file note: %w", err)
			}
		}
		return s.finish(ctx, tx, in.TenantID, f.ID, res)
	}
	if f == nil {
		if err := checkClash(ctx, tx, in.TenantID, in.Scope, path); err != nil {
			return nil, err
		}
	}
	fileID, created, err := ensureFile(ctx, tx, in, path, f)
	if err != nil {
		return nil, err
	}
	res.Created = created
	if err := s.addVersion(ctx, tx, in, fileID, sum); err != nil {
		return nil, err
	}
	return s.finish(ctx, tx, in.TenantID, fileID, res)
}

// target finds the live file a save lands on, and its path. With
// CheckBase, a file that moved or vanished since the run read it sends
// the save to the conflict path beside it instead.
func target(ctx context.Context, tx pgx.Tx, in WriteInput, sum string, res *WriteResult) (*File, string, error) {
	path := in.Path
	f, err := getLive(ctx, tx, in.TenantID, in.Scope, path, " FOR UPDATE OF f")
	if err != nil && !errors.Is(err, ErrFileNotFound) {
		return nil, "", err
	}
	if !in.CheckBase {
		return f, path, nil
	}
	// Someone else saved this file since the run read it; or the run
	// started from a file that has since been deleted, and saving would
	// quietly bring back what a person removed.
	moved := f != nil && !sameVersion(f.CurrentVersionID, in.BaseVersionID) && f.SHA256 != sum
	gone := f == nil && in.BaseVersionID != nil
	if !moved && !gone {
		return f, path, nil
	}
	res.Conflict, res.Deleted = true, gone
	if path, err = ConflictPath(in.Path, in.ConflictSuffix); err != nil {
		return nil, "", err
	}
	f, err = getLive(ctx, tx, in.TenantID, in.Scope, path, " FOR UPDATE OF f")
	if err != nil && !errors.Is(err, ErrFileNotFound) {
		return nil, "", err
	}
	return f, path, nil
}

// addVersion makes sum the file's current version, marks what it
// replaces as superseded now, and drops the oldest versions past the cap
// (never the new one or the one it replaced).
func (s *Store) addVersion(ctx context.Context, tx pgx.Tx, in WriteInput, fileID uuid.UUID, sum string) error {
	var versionID uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO file_versions (tenant_id, file_id, sha256, size, run_id, created_by)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		in.TenantID, fileID, sum, len(in.Data), in.RunID, in.CreatedBy).Scan(&versionID)
	if err != nil {
		return fmt.Errorf("saving file version: %w", err)
	}
	if _, err = tx.Exec(ctx, `
		UPDATE file_versions SET superseded_at = now()
		WHERE tenant_id = $1 AND file_id = $2 AND id <> $3 AND superseded_at IS NULL`,
		in.TenantID, fileID, versionID); err != nil {
		return fmt.Errorf("retiring the previous version: %w", err)
	}
	_, err = tx.Exec(ctx, `
		UPDATE files SET current_version_id = $3, note = COALESCE($4, note),
			note_by = CASE WHEN $4::text IS NULL THEN note_by ELSE $5 END,
			note_at = CASE WHEN $4::text IS NULL THEN note_at ELSE now() END,
			updated_at = now()
		WHERE tenant_id = $1 AND id = $2`, in.TenantID, fileID, versionID, in.Note, in.CreatedBy)
	if err != nil {
		return fmt.Errorf("pointing file at its new version: %w", err)
	}
	keep := max(s.MaxVersions, 2)
	_, err = tx.Exec(ctx, `
		DELETE FROM file_versions WHERE tenant_id = $1 AND file_id = $2 AND id IN (
			SELECT id FROM file_versions WHERE tenant_id = $1 AND file_id = $2
			ORDER BY (id = $3) DESC, created_at DESC, id OFFSET $4)`,
		in.TenantID, fileID, versionID, keep)
	if err != nil {
		return fmt.Errorf("dropping the oldest versions: %w", err)
	}
	return nil
}

func (s *Store) finish(ctx context.Context, tx pgx.Tx, tenantID, fileID uuid.UUID, res *WriteResult) (*WriteResult, error) {
	f, err := scanFile(tx.QueryRow(ctx, `SELECT `+fileColumns+fileFrom+`
		WHERE f.tenant_id = $1 AND f.id = $2`, tenantID, fileID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("saving kept file: %w", err)
	}
	res.File = f
	return res, nil
}

// ensureFile returns the files row a new version goes on: the live one,
// else the most recently deleted one at that path brought back (so its
// history continues), else a new row.
func ensureFile(ctx context.Context, tx pgx.Tx, in WriteInput, path string, live *File) (uuid.UUID, bool, error) {
	if live != nil {
		return live.ID, false, nil
	}
	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		UPDATE files SET deleted_at = NULL, deleted_by = NULL, note = '', note_by = NULL, note_at = NULL, updated_at = now()
		WHERE tenant_id = $1 AND id = (
			SELECT f.id FROM files f
			WHERE f.tenant_id = $1 AND`+scopeMatch+` AND f.path = $5 AND f.deleted_at IS NOT NULL
			ORDER BY f.deleted_at DESC LIMIT 1 FOR UPDATE)
		RETURNING id`, in.TenantID, in.Scope.Kind, in.Scope.ID, in.Scope.SubjectUserID, path).Scan(&id)
	if err == nil {
		return id, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, fmt.Errorf("restoring kept file: %w", err)
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO files (tenant_id, scope_kind, scope_id, subject_user_id, path, created_by)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		in.TenantID, in.Scope.Kind, in.Scope.ID, in.Scope.SubjectUserID, path, in.CreatedBy).Scan(&id)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("creating kept file: %w", err)
	}
	return id, true, nil
}

func sameVersion(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// ScopeUsage is what a scope holds: the bytes of every version of its
// files, old versions and deleted files included (each distinct content
// once), and how many live files there are. History is charged to the
// scope it belongs to, so one scope cannot fill the tenant's quota with
// versions nobody can see.
func (s *Store) ScopeUsage(ctx context.Context, tenantID uuid.UUID, scope Scope) (bytes int64, count int, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT
		  (SELECT COALESCE(sum(d.size), 0)::bigint FROM (
		      SELECT DISTINCT v.sha256, v.size FROM file_versions v
		      JOIN files f ON f.id = v.file_id AND f.tenant_id = v.tenant_id
		      WHERE f.tenant_id = $1 AND`+scopeMatch+`) d),
		  (SELECT count(*) FROM files f
		   WHERE f.tenant_id = $1 AND`+scopeMatch+` AND f.deleted_at IS NULL)`,
		tenantID, scope.Kind, scope.ID, scope.SubjectUserID).Scan(&bytes, &count)
	if err != nil {
		return 0, 0, fmt.Errorf("measuring scope usage: %w", err)
	}
	return bytes, count, nil
}

// TenantUsage is the bytes a tenant actually stores: every blob once,
// old versions included.
func (s *Store) TenantUsage(ctx context.Context, tenantID uuid.UUID) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(sum(size), 0)::bigint FROM file_blobs WHERE tenant_id = $1`, tenantID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("measuring tenant usage: %w", err)
	}
	return n, nil
}

// RunUsage is what one agent run has saved so far: versions and bytes.
func (s *Store) RunUsage(ctx context.Context, tenantID, runID uuid.UUID) (count int, bytes int64, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT count(*), COALESCE(sum(size), 0)::bigint FROM file_versions
		WHERE tenant_id = $1 AND run_id = $2`, tenantID, runID).Scan(&count, &bytes)
	if err != nil {
		return 0, 0, fmt.Errorf("measuring run usage: %w", err)
	}
	return count, bytes, nil
}
