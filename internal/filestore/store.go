package filestore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ScopeKind says whose a kept file is.
type ScopeKind string

const (
	// ScopeAgent is an agent's own files; Scope.ID is the agent's user id.
	ScopeAgent ScopeKind = "agent"
	// ScopeAgentUser is an agent's files about one person; Scope.ID is the
	// agent and Scope.SubjectUserID the person.
	ScopeAgentUser ScopeKind = "agent_user"
	// ScopeRole is shared with a role's members; Scope.ID is the role.
	ScopeRole ScopeKind = "role"
	// ScopeTenant is shared across the business; Scope.ID is the tenant.
	ScopeTenant ScopeKind = "tenant"
)

// Scope names one place files are kept.
type Scope struct {
	Kind          ScopeKind
	ID            uuid.UUID
	SubjectUserID *uuid.UUID // set for ScopeAgentUser only
}

// Same reports whether two scopes are the same place.
func (s Scope) Same(o Scope) bool {
	if s.Kind != o.Kind || s.ID != o.ID || (s.SubjectUserID == nil) != (o.SubjectUserID == nil) {
		return false
	}
	return s.SubjectUserID == nil || *s.SubjectUserID == *o.SubjectUserID
}

// File is one kept file with its current version.
type File struct {
	ID               uuid.UUID
	TenantID         uuid.UUID
	Scope            Scope
	Path             string
	Note             string
	CurrentVersionID *uuid.UUID
	DeletedAt        *time.Time
	CreatedBy        *uuid.UUID
	CreatedAt        time.Time
	UpdatedAt        time.Time
	// NoteBy and NoteAt say who set the note that is there, and when. A
	// note is not versioned.
	NoteBy *uuid.UUID
	NoteAt *time.Time
	// From the current version; zero when the file has none.
	SHA256    string
	Size      int64
	RunID     *uuid.UUID // the run that last changed it; nil if a person did
	ChangedBy *uuid.UUID
	ChangedAt *time.Time
}

// Version is one saved state of a file.
type Version struct {
	ID        uuid.UUID
	FileID    uuid.UUID
	SHA256    string
	Size      int64
	RunID     *uuid.UUID
	CreatedBy *uuid.UUID
	CreatedAt time.Time
}

// ErrFileNotFound is returned when a file does not exist in the tenant.
var ErrFileNotFound = errors.New("kept file not found")

// Store keeps files and versions in Postgres and bytes in a Blobstore.
type Store struct {
	pool  *pgxpool.Pool
	blobs Blobstore
	// MaxVersions is how many versions one file keeps; saving another
	// drops the oldest. Never fewer than two: the current one and the
	// one it replaced.
	MaxVersions int
}

// DefaultMaxVersions is how many versions a file keeps.
const DefaultMaxVersions = 20

// New returns a Store on the Postgres Blobstore.
func New(pool *pgxpool.Pool) *Store {
	return NewWithBlobstore(pool, NewPostgresBlobstore(pool))
}

// NewWithBlobstore returns a Store that keeps bytes in blobs.
func NewWithBlobstore(pool *pgxpool.Pool, blobs Blobstore) *Store {
	return &Store{pool: pool, blobs: blobs, MaxVersions: DefaultMaxVersions}
}

const fileColumns = `f.id, f.tenant_id, f.scope_kind, f.scope_id, f.subject_user_id, f.path, f.note,
	f.current_version_id, f.deleted_at, f.created_by, f.created_at, f.updated_at, f.note_by, f.note_at,
	COALESCE(v.sha256, ''), COALESCE(v.size, 0), v.run_id, v.created_by, v.created_at`

const fileFrom = ` FROM files f
	LEFT JOIN file_versions v ON v.id = f.current_version_id AND v.tenant_id = f.tenant_id`

func scanFile(row pgx.Row) (*File, error) {
	f := &File{}
	err := row.Scan(&f.ID, &f.TenantID, &f.Scope.Kind, &f.Scope.ID, &f.Scope.SubjectUserID, &f.Path, &f.Note,
		&f.CurrentVersionID, &f.DeletedAt, &f.CreatedBy, &f.CreatedAt, &f.UpdatedAt, &f.NoteBy, &f.NoteAt,
		&f.SHA256, &f.Size, &f.RunID, &f.ChangedBy, &f.ChangedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrFileNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scanning kept file: %w", err)
	}
	return f, nil
}

// querier is what both the pool and a transaction offer.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

const scopeMatch = ` f.scope_kind = $2 AND f.scope_id = $3 AND f.subject_user_id IS NOT DISTINCT FROM $4`

// Get returns the live file at path in a scope.
func (s *Store) Get(ctx context.Context, tenantID uuid.UUID, scope Scope, path string) (*File, error) {
	return getLive(ctx, s.pool, tenantID, scope, path, "")
}

func getLive(ctx context.Context, q querier, tenantID uuid.UUID, scope Scope, path, lock string) (*File, error) {
	return scanFile(q.QueryRow(ctx, `SELECT `+fileColumns+fileFrom+`
		WHERE f.tenant_id = $1 AND`+scopeMatch+` AND f.path = $5 AND f.deleted_at IS NULL`+lock,
		tenantID, scope.Kind, scope.ID, scope.SubjectUserID, path))
}

// GetByID returns a file by id, deleted or not.
func (s *Store) GetByID(ctx context.Context, tenantID, fileID uuid.UUID) (*File, error) {
	return scanFile(s.pool.QueryRow(ctx, `SELECT `+fileColumns+fileFrom+`
		WHERE f.tenant_id = $1 AND f.id = $2`, tenantID, fileID))
}

// List returns the live files in the given scopes, ordered by scope and
// path. No scopes means no files.
func (s *Store) List(ctx context.Context, tenantID uuid.UUID, scopes []Scope) ([]File, error) {
	return s.ListPage(ctx, tenantID, scopes, 0, 0)
}

// ListPage is List from offset on, at most limit files (zero: no limit).
func (s *Store) ListPage(ctx context.Context, tenantID uuid.UUID, scopes []Scope, offset, limit int) ([]File, error) {
	if len(scopes) == 0 {
		return nil, nil
	}
	kinds := make([]string, len(scopes))
	ids := make([]uuid.UUID, len(scopes))
	subjects := make([]*uuid.UUID, len(scopes))
	for i, sc := range scopes {
		kinds[i], ids[i], subjects[i] = string(sc.Kind), sc.ID, sc.SubjectUserID
	}
	var lim *int
	if limit > 0 {
		lim = &limit
	}
	rows, err := s.pool.Query(ctx, `SELECT `+fileColumns+fileFrom+`
		WHERE f.tenant_id = $1 AND f.deleted_at IS NULL
		  AND EXISTS (
			SELECT 1 FROM unnest($2::text[], $3::uuid[], $4::uuid[]) AS s(kind, id, subject)
			WHERE s.kind = f.scope_kind AND s.id = f.scope_id
			  AND s.subject IS NOT DISTINCT FROM f.subject_user_id)
		ORDER BY f.scope_kind, f.scope_id, f.subject_user_id, f.path
		OFFSET $5 LIMIT $6`,
		tenantID, kinds, ids, subjects, max(offset, 0), lim)
	if err != nil {
		return nil, fmt.Errorf("listing kept files: %w", err)
	}
	return scanFiles(rows)
}

func scanFiles(rows pgx.Rows) ([]File, error) {
	defer rows.Close()
	var out []File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

// Read returns the bytes of one version of a tenant's file, by hash.
func (s *Store) Read(ctx context.Context, tenantID uuid.UUID, sha256 string) ([]byte, error) {
	return s.blobs.Get(ctx, tenantID, sha256)
}

// ReadRange returns at most limit bytes of a version from offset on,
// without loading the rest.
func (s *Store) ReadRange(ctx context.Context, tenantID uuid.UUID, sha256 string, offset, limit int64) ([]byte, error) {
	return s.blobs.GetRange(ctx, tenantID, sha256, offset, limit)
}

// History returns a file's versions, newest first.
func (s *Store) History(ctx context.Context, tenantID, fileID uuid.UUID) ([]Version, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, file_id, sha256, size, run_id, created_by, created_at
		FROM file_versions WHERE tenant_id = $1 AND file_id = $2
		ORDER BY created_at DESC, id`, tenantID, fileID)
	if err != nil {
		return nil, fmt.Errorf("listing file versions: %w", err)
	}
	defer rows.Close()
	var out []Version
	for rows.Next() {
		var v Version
		if err := rows.Scan(&v.ID, &v.FileID, &v.SHA256, &v.Size, &v.RunID, &v.CreatedBy, &v.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning file version: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetVersion returns one version of a file.
func (s *Store) GetVersion(ctx context.Context, tenantID, fileID, versionID uuid.UUID) (*Version, error) {
	var v Version
	err := s.pool.QueryRow(ctx, `
		SELECT id, file_id, sha256, size, run_id, created_by, created_at
		FROM file_versions WHERE tenant_id = $1 AND file_id = $2 AND id = $3`,
		tenantID, fileID, versionID).Scan(&v.ID, &v.FileID, &v.SHA256, &v.Size, &v.RunID, &v.CreatedBy, &v.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrFileNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("loading file version: %w", err)
	}
	return &v, nil
}

// Delete soft-deletes a live file. Its versions stay until pruning, and
// the path is free for a new file.
func (s *Store) Delete(ctx context.Context, tenantID, fileID uuid.UUID, by *uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE files SET deleted_at = now(), deleted_by = $3, updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL`, tenantID, fileID, by)
	if err != nil {
		return fmt.Errorf("deleting kept file: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrFileNotFound
	}
	return nil
}

// ScopesInUse returns the agent and agent_user scopes that hold at least
// one live file, for a listing across agents.
func (s *Store) ScopesInUse(ctx context.Context, tenantID uuid.UUID) ([]Scope, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT scope_kind, scope_id, subject_user_id FROM files
		WHERE tenant_id = $1 AND deleted_at IS NULL AND scope_kind IN ('agent', 'agent_user')`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("listing scopes in use: %w", err)
	}
	defer rows.Close()
	var out []Scope
	for rows.Next() {
		var sc Scope
		if err := rows.Scan(&sc.Kind, &sc.ID, &sc.SubjectUserID); err != nil {
			return nil, fmt.Errorf("scanning scope: %w", err)
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}
