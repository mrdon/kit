package models

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrMemoryScopeFull is returned when a save would put more live
	// memories in one scope than MemoryWrite.Cap allows.
	ErrMemoryScopeFull = errors.New("memory scope is full")
	// ErrMemoryNameTaken is returned when an edit renames a memory to a
	// name another memory in the same scope already has.
	ErrMemoryNameTaken = errors.New("another memory in that scope already has that name")
)

// MemoryWrite is one save. The caller (services.MemoryService) has already
// decided the writer may address this scope; nothing here checks that.
type MemoryWrite struct {
	TenantID uuid.UUID
	// RoleID or ScopeUserID picks the scopes row; both nil is tenant-wide.
	// An agent's memory uses the agent's own user scope row.
	RoleID      *uuid.UUID
	ScopeUserID *uuid.UUID
	// AgentUserID and SubjectUserID mark an agent's memory and, for
	// "agent + user", who it is about.
	AgentUserID   *uuid.UUID
	SubjectUserID *uuid.UUID

	Content     string
	Kind        string // empty stores NULL (reads as fact)
	Name        string // optional; saving the same name in the same scope overwrites
	Key         string // optional dedup key, same overwrite rule; not both with Name
	Description string
	ExpiresAt   *time.Time
	SessionID   uuid.UUID // uuid.Nil when there is no enclosing session

	// Cap, when positive, is the most live memories the exact scope may
	// hold. A save that would add one more fails with ErrMemoryScopeFull;
	// overwriting an existing name or key never does.
	Cap int
}

// SaveMemory inserts a memory, or overwrites the one that already has this
// name (or key) in exactly this scope. It reports the row's id and whether
// it overwrote.
func SaveMemory(ctx context.Context, pool *pgxpool.Pool, w MemoryWrite) (uuid.UUID, bool, error) {
	if w.RoleID != nil && w.ScopeUserID != nil {
		return uuid.Nil, false, errors.New("memory scope cannot have both a role and a user")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("beginning tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	scopeID, err := GetOrCreateScopeTx(ctx, tx, w.TenantID, w.RoleID, w.ScopeUserID)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("get-or-create scope: %w", err)
	}
	// Serialize saves into one scope: the lookup-then-write below and the
	// cap count are only right if nobody else is mid-save.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM scopes WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, w.TenantID, scopeID); err != nil {
		return uuid.Nil, false, fmt.Errorf("locking scope: %w", err)
	}

	existing, err := findMemoryToOverwrite(ctx, tx, w, scopeID)
	if err != nil {
		return uuid.Nil, false, err
	}
	if existing != uuid.Nil {
		if err := overwriteMemory(ctx, tx, w, existing); err != nil {
			return uuid.Nil, false, err
		}
		return existing, true, tx.Commit(ctx)
	}
	if err := checkMemoryCap(ctx, tx, w, scopeID); err != nil {
		return uuid.Nil, false, err
	}
	id := uuid.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO memories (id, tenant_id, content, key, scope_id, source_session_id,
			agent_user_id, subject_user_id, kind, name, description, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	`, id, w.TenantID, w.Content, nilIfBlank(w.Key), scopeID, nilIfNilUUID(w.SessionID),
		w.AgentUserID, w.SubjectUserID, nilIfBlank(w.Kind), nilIfBlank(w.Name), nilIfBlank(w.Description), w.ExpiresAt); err != nil {
		return uuid.Nil, false, fmt.Errorf("creating memory: %w", err)
	}
	return id, false, tx.Commit(ctx)
}

// exactScope matches the rows that share w's scope exactly: the scopes row
// and the same subject (or none). $1 tenant, $2 scope, $3 subject.
const exactScope = `tenant_id = $1 AND scope_id = $2 AND subject_user_id IS NOT DISTINCT FROM $3`

func findMemoryToOverwrite(ctx context.Context, tx pgx.Tx, w MemoryWrite, scopeID uuid.UUID) (uuid.UUID, error) {
	var match, val string
	switch {
	case w.Key != "":
		match, val = "key = $4", w.Key
	case w.Name != "":
		match, val = "lower(name) = lower($4)", w.Name
	default:
		return uuid.Nil, nil
	}
	var id uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM memories WHERE `+exactScope+` AND `+match+` LIMIT 1`,
		w.TenantID, scopeID, w.SubjectUserID, val).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("looking up memory to overwrite: %w", err)
	}
	return id, nil
}

// overwriteMemory replaces a named or keyed memory's value in place. An
// overwrite is a fresh statement of the memory, so kind, description and
// expiry are taken from the new save, not kept from the old one.
func overwriteMemory(ctx context.Context, tx pgx.Tx, w MemoryWrite, id uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE memories
		   SET content = $3, kind = COALESCE($4, kind), description = COALESCE($5, description),
		       expires_at = $6, source_session_id = $7, agent_user_id = $8, updated_at = now()
		 WHERE tenant_id = $1 AND id = $2
	`, w.TenantID, id, w.Content, nilIfBlank(w.Kind), nilIfBlank(w.Description), w.ExpiresAt,
		nilIfNilUUID(w.SessionID), w.AgentUserID)
	if err != nil {
		return fmt.Errorf("overwriting memory: %w", err)
	}
	return nil
}

func checkMemoryCap(ctx context.Context, tx pgx.Tx, w MemoryWrite, scopeID uuid.UUID) error {
	if w.Cap <= 0 {
		return nil
	}
	var n int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM memories WHERE `+exactScope+` AND (expires_at IS NULL OR expires_at > now())`,
		w.TenantID, scopeID, w.SubjectUserID).Scan(&n); err != nil {
		return fmt.Errorf("counting memories in scope: %w", err)
	}
	if n >= w.Cap {
		return ErrMemoryScopeFull
	}
	return nil
}

// MemoryEdit is a change to one existing memory. Nil fields are left as
// they are.
type MemoryEdit struct {
	Content     *string
	Kind        *string
	Name        *string
	Description *string
	// SetExpiry applies ExpiresAt, including nil to make the memory
	// permanent again.
	SetExpiry bool
	ExpiresAt *time.Time
}

// EditMemory changes a memory v may change. One it may not change, or
// that doesn't exist, is ErrMemoryNotFound.
func EditMemory(ctx context.Context, pool *pgxpool.Pool, v MemoryViewer, id uuid.UUID, e MemoryEdit) error {
	a := &memArgs{vals: []any{v.TenantID, id}}
	sql := `UPDATE memories m
		   SET content = COALESCE(` + a.add(e.Content) + `, m.content),
		       kind = COALESCE(` + a.add(e.Kind) + `, m.kind),
		       name = COALESCE(` + a.add(e.Name) + `, m.name),
		       description = COALESCE(` + a.add(e.Description) + `, m.description),
		       expires_at = CASE WHEN ` + a.add(e.SetExpiry) + ` THEN ` + a.add(e.ExpiresAt) + `::timestamptz ELSE m.expires_at END,
		       updated_at = now()
		  FROM scopes sc
		 WHERE m.tenant_id = $1 AND m.id = $2
		   AND sc.id = m.scope_id AND sc.tenant_id = m.tenant_id
		   AND (` + v.modifySQL(a) + `)`
	tag, err := pool.Exec(ctx, sql, a.vals...)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrMemoryNameTaken
	}
	if err != nil {
		return fmt.Errorf("editing memory: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrMemoryNotFound
	}
	return nil
}

// ForgetMemory deletes a memory v may change. One it may not change, or
// that doesn't exist, is ErrMemoryNotFound.
func ForgetMemory(ctx context.Context, pool *pgxpool.Pool, v MemoryViewer, id uuid.UUID) error {
	a := &memArgs{vals: []any{v.TenantID, id}}
	tag, err := pool.Exec(ctx, `
		DELETE FROM memories m
		 USING scopes sc
		 WHERE m.tenant_id = $1 AND m.id = $2
		   AND sc.id = m.scope_id AND sc.tenant_id = m.tenant_id
		   AND (`+v.modifySQL(a)+`)`, a.vals...)
	if err != nil {
		return fmt.Errorf("forgetting memory: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrMemoryNotFound
	}
	return nil
}

func nilIfBlank(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nilIfNilUUID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}
