// Package filestore is where kept files live: what agents and people keep
// between agent runs (docs/agent-sandbox.md, sections 3, 4 and 6). Bytes
// go through a Blobstore, addressed by sha256 within one tenant; Store
// keeps the files, their versions and their scopes in Postgres.
//
// Nothing here decides who may read or write a file. That is
// services.FileService, the only caller outside tests.
package filestore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MaxFileBytes caps one kept file. Files this size load into memory
// without trouble; anything bigger is a sign to move to object storage.
const MaxFileBytes = 25 << 20

// ErrBlobNotFound is returned by Blobstore.Get for a hash the tenant has
// no blob for.
var ErrBlobNotFound = errors.New("blob not found")

// Blobstore stores bytes by their sha256, per tenant. Two tenants that
// store the same bytes hold two blobs: there is no cross-tenant dedupe,
// so a hash can never be used to ask whether someone else has a file.
//
// Postgres is the first implementation; object storage is a swap later.
type Blobstore interface {
	// Put stores data and returns its sha256 in lowercase hex. Storing
	// the same bytes twice is not an error.
	Put(ctx context.Context, tenantID uuid.UUID, data []byte) (string, error)
	// Get returns the bytes stored under sha256 for this tenant.
	Get(ctx context.Context, tenantID uuid.UUID, sha256 string) ([]byte, error)
	// GetRange returns at most limit bytes from offset on, without
	// loading the rest.
	GetRange(ctx context.Context, tenantID uuid.UUID, sha256 string, offset, limit int64) ([]byte, error)
	// DeleteUnused removes a blob that was last stored before the given
	// time. A blob stored (again) since then is left alone: a save puts
	// the blob before the version that points at it, and that save must
	// not lose its bytes to a prune running at the same moment. Deleting
	// one that is not there is not an error.
	DeleteUnused(ctx context.Context, tenantID uuid.UUID, sha256 string, storedBefore time.Time) error
}

// Hash returns the sha256 of data in lowercase hex.
func Hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// pgBlobstore keeps blobs in file_blobs.bytes, so Postgres backups cover
// them.
type pgBlobstore struct{ pool *pgxpool.Pool }

// NewPostgresBlobstore returns the Postgres Blobstore.
func NewPostgresBlobstore(pool *pgxpool.Pool) Blobstore { return &pgBlobstore{pool: pool} }

func (b *pgBlobstore) Put(ctx context.Context, tenantID uuid.UUID, data []byte) (string, error) {
	if len(data) > MaxFileBytes {
		return "", fmt.Errorf("blob is %d bytes, over the %d MB cap", len(data), MaxFileBytes>>20)
	}
	if data == nil {
		data = []byte{} // an empty file is a file; NULL is not
	}
	// Storing bytes that are already there refreshes created_at: that is
	// the blob's "last stored" time, which keeps a prune from deleting
	// it before this save's version exists (see DeleteUnused).
	sum := Hash(data)
	_, err := b.pool.Exec(ctx, `
		INSERT INTO file_blobs (tenant_id, sha256, size, bytes) VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id, sha256) DO UPDATE SET created_at = now()`, tenantID, sum, len(data), data)
	if err != nil {
		return "", fmt.Errorf("storing blob: %w", err)
	}
	return sum, nil
}

func (b *pgBlobstore) Get(ctx context.Context, tenantID uuid.UUID, sum string) ([]byte, error) {
	var data []byte
	err := b.pool.QueryRow(ctx,
		`SELECT bytes FROM file_blobs WHERE tenant_id = $1 AND sha256 = $2`, tenantID, sum).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrBlobNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("loading blob: %w", err)
	}
	if data == nil {
		data = []byte{}
	}
	return data, nil
}

func (b *pgBlobstore) GetRange(ctx context.Context, tenantID uuid.UUID, sum string, offset, limit int64) ([]byte, error) {
	var data []byte
	err := b.pool.QueryRow(ctx, `
		SELECT substring(bytes FROM $3::int FOR $4::int) FROM file_blobs WHERE tenant_id = $1 AND sha256 = $2`,
		tenantID, sum, max(offset, 0)+1, max(limit, 0)).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrBlobNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("loading blob: %w", err)
	}
	return data, nil
}

func (b *pgBlobstore) DeleteUnused(ctx context.Context, tenantID uuid.UUID, sum string, storedBefore time.Time) error {
	_, err := b.pool.Exec(ctx,
		`DELETE FROM file_blobs WHERE tenant_id = $1 AND sha256 = $2 AND created_at < $3`, tenantID, sum, storedBefore)
	if err != nil {
		return fmt.Errorf("deleting blob: %w", err)
	}
	return nil
}
