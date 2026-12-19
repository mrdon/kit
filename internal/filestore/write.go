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
	// meaning "there was no file"). If it moved, the bytes are saved at
	// Path+ConflictSuffix instead, so nothing is overwritten silently
	// and nothing is lost.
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
	// the bytes went to File.Path, which is Path+ConflictSuffix.
	Conflict bool
}

// Write saves bytes as the new current version of a file, creating the
// file if the path is free. The blob is stored first; a blob left with no
// version by a failed save is removed by pruning.
func (s *Store) Write(ctx context.Context, in WriteInput) (*WriteResult, error) {
	if len(in.Data) > MaxFileBytes {
		return nil, fmt.Errorf("file is over the %d MB cap", MaxFileBytes>>20)
	}
	sum, err := s.blobs.Put(ctx, in.TenantID, in.Data)
	if err != nil {
		return nil, err
	}
	// Two saves racing to create the same path: the loser hits the unique
	// index and goes round again, this time finding the winner's file.
	for attempt := 0; ; attempt++ {
		res, err := s.writeTx(ctx, in, sum)
		var pgErr *pgconn.PgError
		if err != nil && attempt < 2 && errors.As(err, &pgErr) && pgErr.Code == "23505" {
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

	res := &WriteResult{}
	path := in.Path
	f, err := getLive(ctx, tx, in.TenantID, in.Scope, path, " FOR UPDATE OF f")
	if err != nil && !errors.Is(err, ErrFileNotFound) {
		return nil, err
	}
	if f != nil && in.CheckBase && !sameVersion(f.CurrentVersionID, in.BaseVersionID) && f.SHA256 != sum {
		// Someone else saved this file since the run read it.
		res.Conflict = true
		path += in.ConflictSuffix
		f, err = getLive(ctx, tx, in.TenantID, in.Scope, path, " FOR UPDATE OF f")
		if err != nil && !errors.Is(err, ErrFileNotFound) {
			return nil, err
		}
	}
	if f != nil && f.SHA256 == sum && f.CurrentVersionID != nil {
		res.Unchanged = true
		if in.Note != nil && *in.Note != f.Note {
			if _, err := tx.Exec(ctx, `UPDATE files SET note = $3, updated_at = now()
				WHERE tenant_id = $1 AND id = $2`, in.TenantID, f.ID, *in.Note); err != nil {
				return nil, fmt.Errorf("setting file note: %w", err)
			}
		}
		return s.finish(ctx, tx, in.TenantID, f.ID, res)
	}
	fileID, created, err := ensureFile(ctx, tx, in, path, f)
	if err != nil {
		return nil, err
	}
	res.Created = created
	var versionID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO file_versions (tenant_id, file_id, sha256, size, run_id, created_by)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		in.TenantID, fileID, sum, len(in.Data), in.RunID, in.CreatedBy).Scan(&versionID)
	if err != nil {
		return nil, fmt.Errorf("saving file version: %w", err)
	}
	_, err = tx.Exec(ctx, `
		UPDATE files SET current_version_id = $3, note = COALESCE($4, note), updated_at = now()
		WHERE tenant_id = $1 AND id = $2`, in.TenantID, fileID, versionID, in.Note)
	if err != nil {
		return nil, fmt.Errorf("pointing file at its new version: %w", err)
	}
	return s.finish(ctx, tx, in.TenantID, fileID, res)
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
		UPDATE files SET deleted_at = NULL, deleted_by = NULL, note = '', updated_at = now()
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

// ScopeUsage is how much a scope holds in live files: their current
// versions' bytes, and how many there are.
func (s *Store) ScopeUsage(ctx context.Context, tenantID uuid.UUID, scope Scope) (bytes int64, count int, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT COALESCE(sum(v.size), 0)::bigint, count(*)`+fileFrom+`
		WHERE f.tenant_id = $1 AND`+scopeMatch+` AND f.deleted_at IS NULL`,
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

// NoteNewFiles gives note to every live file that this run created (all
// its versions are the run's) and that still has no note, and returns
// them.
func (s *Store) NoteNewFiles(ctx context.Context, tenantID, runID uuid.UUID, note string) ([]File, error) {
	rows, err := s.pool.Query(ctx, `
		WITH noted AS (
			UPDATE files f SET note = $3, updated_at = now()
			WHERE f.tenant_id = $1 AND f.deleted_at IS NULL AND f.note = ''
			  AND EXISTS (SELECT 1 FROM file_versions v
			              WHERE v.tenant_id = f.tenant_id AND v.file_id = f.id AND v.run_id = $2)
			  AND NOT EXISTS (SELECT 1 FROM file_versions v
			              WHERE v.tenant_id = f.tenant_id AND v.file_id = f.id AND v.run_id IS DISTINCT FROM $2)
			RETURNING f.id)
		SELECT `+fileColumns+fileFrom+`
		WHERE f.tenant_id = $1 AND f.id IN (SELECT id FROM noted)
		ORDER BY f.scope_kind, f.path`, tenantID, runID, note)
	if err != nil {
		return nil, fmt.Errorf("noting new kept files: %w", err)
	}
	defer rows.Close()
	var out []File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		// The SELECT sees the snapshot from before the UPDATE.
		f.Note = note
		out = append(out, *f)
	}
	return out, rows.Err()
}
