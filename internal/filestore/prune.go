package filestore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// VersionRetention is how long a version is kept after it stopped
	// being the current one, and how long a deleted file is kept before
	// it is removed for good.
	VersionRetention = 90 * 24 * time.Hour
	// blobGrace keeps a blob with no version for a day: a save stores the
	// blob before the version that points at it.
	blobGrace = 24 * time.Hour
)

// PruneResult counts what one prune pass removed.
type PruneResult struct {
	Versions int64
	Files    int64
	Blobs    int64
}

// Any reports whether the pass removed anything.
func (r PruneResult) Any() bool { return r.Versions+r.Files+r.Blobs > 0 }

// Prune is one tenant's housekeeping (docs/agent-sandbox.md, section 7):
// versions that stopped being current longer ago than the retention are
// dropped; files deleted that long ago go entirely; then blobs no version
// references are deleted.
//
// Retention runs from when a version was superseded, not from when it
// was written: a file last saved a year ago and overwritten today keeps
// the year-old version for the full 90 days, because that is the only
// copy of what was there this morning.
func (s *Store) Prune(ctx context.Context, tenantID uuid.UUID, now time.Time) (PruneResult, error) {
	var res PruneResult
	cutoff := now.Add(-VersionRetention)
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM file_versions v
		WHERE v.tenant_id = $1 AND v.superseded_at IS NOT NULL AND v.superseded_at < $2
		  AND NOT EXISTS (SELECT 1 FROM files f
		                  WHERE f.tenant_id = v.tenant_id AND f.current_version_id = v.id)`,
		tenantID, cutoff)
	if err != nil {
		return res, fmt.Errorf("pruning file versions: %w", err)
	}
	res.Versions = tag.RowsAffected()

	tag, err = s.pool.Exec(ctx, `
		DELETE FROM files WHERE tenant_id = $1 AND deleted_at IS NOT NULL AND deleted_at < $2`,
		tenantID, cutoff)
	if err != nil {
		return res, fmt.Errorf("pruning deleted files: %w", err)
	}
	res.Files = tag.RowsAffected()

	res.Blobs, err = s.pruneBlobs(ctx, tenantID, now.Add(-blobGrace))
	return res, err
}

// pruneBlobs deletes the tenant's blobs that no version references and
// that were last stored before the cutoff.
func (s *Store) pruneBlobs(ctx context.Context, tenantID uuid.UUID, before time.Time) (int64, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT b.sha256 FROM file_blobs b
		WHERE b.tenant_id = $1 AND b.created_at < $2
		  AND NOT EXISTS (SELECT 1 FROM file_versions v
		                  WHERE v.tenant_id = b.tenant_id AND v.sha256 = b.sha256)`,
		tenantID, before)
	if err != nil {
		return 0, fmt.Errorf("listing unreferenced blobs: %w", err)
	}
	var sums []string
	for rows.Next() {
		var sum string
		if err := rows.Scan(&sum); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scanning unreferenced blob: %w", err)
		}
		sums = append(sums, sum)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("listing unreferenced blobs: %w", err)
	}
	var deleted int64
	for _, sum := range sums {
		// A blob stored again since the listing has a newer created_at
		// and is left; one a version started pointing at fails on the
		// foreign key.
		err := s.blobs.DeleteUnused(ctx, tenantID, sum, before)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			slog.Debug("blob gained a reference while pruning", "tenant_id", tenantID)
			continue
		}
		if err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}
