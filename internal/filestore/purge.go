package filestore

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// purgeBlobGrace leaves alone a blob stored in the last minute: a save
// in flight may be about to point a version at it.
const purgeBlobGrace = time.Minute

// Purge removes a file for good, deleted or not: the row, every version
// and, at once, the bytes nothing else uses. With historyOnly the file
// and its current version stay and only the older versions go. There is
// no undo. It returns how many versions were removed.
func (s *Store) Purge(ctx context.Context, tenantID, fileID uuid.UUID, historyOnly bool) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("purging kept file: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var exists bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM files WHERE tenant_id = $1 AND id = $2 FOR UPDATE)`,
		tenantID, fileID).Scan(&exists)
	if err != nil {
		return 0, fmt.Errorf("purging kept file: %w", err)
	}
	if !exists {
		return 0, ErrFileNotFound
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM file_versions v WHERE v.tenant_id = $1 AND v.file_id = $2
		  AND ($3 = false OR NOT EXISTS (SELECT 1 FROM files f
		        WHERE f.tenant_id = v.tenant_id AND f.current_version_id = v.id))`,
		tenantID, fileID, historyOnly)
	if err != nil {
		return 0, fmt.Errorf("purging file versions: %w", err)
	}
	if !historyOnly {
		if _, err := tx.Exec(ctx, `DELETE FROM files WHERE tenant_id = $1 AND id = $2`, tenantID, fileID); err != nil {
			return 0, fmt.Errorf("purging kept file: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("purging kept file: %w", err)
	}
	// Release the space now rather than at the next prune: that is what
	// a purge is for.
	if _, err := s.pruneBlobs(ctx, tenantID, time.Now().Add(-purgeBlobGrace)); err != nil {
		return tag.RowsAffected(), err
	}
	return tag.RowsAffected(), nil
}

// DeleteScope soft-deletes every live file in a scope, as Delete does
// one. It is for a scope that is going away (a role being deleted), so
// its files do not live on where nobody can find them.
func (s *Store) DeleteScope(ctx context.Context, tenantID uuid.UUID, scope Scope, by *uuid.UUID) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE files f SET deleted_at = now(), deleted_by = $5, updated_at = now()
		WHERE f.tenant_id = $1 AND`+scopeMatch+` AND f.deleted_at IS NULL`,
		tenantID, scope.Kind, scope.ID, scope.SubjectUserID, by)
	if err != nil {
		return 0, fmt.Errorf("deleting a scope's kept files: %w", err)
	}
	return tag.RowsAffected(), nil
}

// TrimScopeHistory drops the oldest superseded versions in a scope until
// at least need bytes of versions are gone, to make room for a save. It
// never drops a file's current version or the one that version
// replaced, so the last change to every file can always be undone. It
// returns the bytes of the versions dropped.
func (s *Store) TrimScopeHistory(ctx context.Context, tenantID uuid.UUID, scope Scope, need int64) (int64, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, size FROM (
			SELECT v.id, v.size, v.created_at,
			       row_number() OVER (PARTITION BY v.file_id ORDER BY v.created_at DESC, v.id) AS age
			FROM file_versions v
			JOIN files f ON f.id = v.file_id AND f.tenant_id = v.tenant_id
			WHERE f.tenant_id = $1 AND`+scopeMatch+`
			  AND f.current_version_id IS DISTINCT FROM v.id) old
		WHERE age > 1 ORDER BY created_at, id LIMIT 1000`,
		tenantID, scope.Kind, scope.ID, scope.SubjectUserID)
	if err != nil {
		return 0, fmt.Errorf("listing old versions: %w", err)
	}
	var ids []uuid.UUID
	var freed int64
	for rows.Next() && freed < need {
		var id uuid.UUID
		var size int64
		if err := rows.Scan(&id, &size); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scanning old version: %w", err)
		}
		ids = append(ids, id)
		freed += size
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("listing old versions: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM file_versions WHERE tenant_id = $1 AND id = ANY($2)`, tenantID, ids); err != nil {
		return 0, fmt.Errorf("dropping old versions: %w", err)
	}
	if _, err := s.pruneBlobs(ctx, tenantID, time.Now().Add(-purgeBlobGrace)); err != nil {
		return freed, err
	}
	return freed, nil
}
