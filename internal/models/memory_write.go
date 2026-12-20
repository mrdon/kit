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
	// ErrMemoryNameHeld is returned when a save names (or keys) a memory
	// that exists in the scope and that the writer may not change. Saving
	// by name must never do what editing by id would refuse.
	ErrMemoryNameHeld = errors.New("that name is taken by a memory you can't change; ask an admin, or save under another name")
)

// MemoryWrite is one save. The caller (services.MemoryService) has already
// decided the writer may address this scope; nothing here checks that.
type MemoryWrite struct {
	TenantID uuid.UUID
	// Writer is who is saving. It is recorded as the author, and decides
	// whether a save may overwrite the memory that already has its name:
	// only one the writer could edit by id.
	Writer MemoryViewer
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

	// DataOnly marks a save of data a program produced (a scheduled
	// script's output). It never has a kind, and it never overwrites a
	// standing instruction: a key that names one fails with
	// ErrMemoryNameHeld instead of putting the data where agents take
	// orders from.
	DataOnly bool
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

	if w.DataOnly {
		w.Kind = ""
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
	if w.Kind == MemoryKindFeedback && !w.Writer.mayCreateFeedback(w) {
		// The service refuses this with a better message first; this is
		// the floor under it.
		return uuid.Nil, false, ErrMemoryNameHeld
	}
	if err := checkMemoryCap(ctx, tx, w, scopeID); err != nil {
		return uuid.Nil, false, err
	}
	id := uuid.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO memories (id, tenant_id, content, key, scope_id, source_session_id,
			agent_user_id, subject_user_id, kind, name, description, expires_at, author_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
	`, id, w.TenantID, w.Content, nilIfBlank(w.Key), scopeID, nilIfNilUUID(w.SessionID),
		w.AgentUserID, w.SubjectUserID, nilIfBlank(w.Kind), nilIfBlank(w.Name), nilIfBlank(w.Description), w.ExpiresAt,
		nilIfNilUUID(w.Writer.UserID)); err != nil {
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

// mayCreateFeedback reports whether the writer may put a standing
// instruction in w's scope: an agent never in a role, a non-admin never
// tenant-wide.
func (v MemoryViewer) mayCreateFeedback(w MemoryWrite) bool {
	switch {
	case v.Agent && v.SubjectID != nil:
		return false
	case v.Agent:
		return w.RoleID == nil
	case !v.Admin:
		return w.RoleID != nil || w.ScopeUserID != nil
	}
	return true
}

// overwriteMemory replaces a named or keyed memory's value in place, if
// the writer could have edited that memory by id. The new save's content
// and end date replace the old ones (no end date means it no longer
// expires); its kind and description replace the old ones when given and
// are kept when left out. A memory that is, or stays, a standing
// instruction can only be overwritten where the writer may create one.
//
// One exception to "could have edited by id": a keyed memory with no kind
// is a cursor or watermark, not an instruction, and any person who can
// address its scope may advance it, whoever advanced it last, as they
// always could. Scheduled jobs that run as different people keep a shared
// watermark that way. The exception never reaches an agent, an agent's
// memory, or a save that would make the row a standing instruction.
func overwriteMemory(ctx context.Context, tx pgx.Tx, w MemoryWrite, id uuid.UUID) error {
	a := &memArgs{vals: []any{w.TenantID, id}}
	kind := a.add(nilIfBlank(w.Kind))
	set := `content = ` + a.add(w.Content) + `,
		       kind = COALESCE(` + kind + `, m.kind),
		       description = COALESCE(` + a.add(nilIfBlank(w.Description)) + `, m.description),
		       expires_at = ` + a.add(w.ExpiresAt) + `::timestamptz,
		       source_session_id = ` + a.add(nilIfNilUUID(w.SessionID)) + `,
		       agent_user_id = ` + a.add(w.AgentUserID) + `,
		       author_user_id = ` + a.add(nilIfNilUUID(w.Writer.UserID)) + `,
		       updated_at = now()`
	allowed := w.Writer.modifySQL(a)
	if w.Key != "" && !w.Writer.Agent {
		allowed += " OR (m.key IS NOT NULL AND m.kind IS NULL AND " + memUnowned +
			" AND m.subject_user_id IS NULL AND " + kind + "::text IS DISTINCT FROM 'feedback')"
	}
	where := "(" + allowed + ")"
	if w.DataOnly {
		where += " AND m.kind IS DISTINCT FROM 'feedback'"
	}
	if guard := w.Writer.feedbackGuardSQL(); guard != "" {
		where += " AND (COALESCE(" + kind + ", m.kind) IS DISTINCT FROM 'feedback' OR " + guard + ")"
	}
	tag, err := tx.Exec(ctx, `
		UPDATE memories m
		   SET `+set+`
		  FROM scopes sc
		 WHERE m.tenant_id = $1 AND m.id = $2
		   AND sc.id = m.scope_id AND sc.tenant_id = m.tenant_id
		   AND `+where, a.vals...)
	if err != nil {
		return fmt.Errorf("overwriting memory: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrMemoryNameHeld
	}
	return nil
}

func checkMemoryCap(ctx context.Context, tx pgx.Tx, w MemoryWrite, scopeID uuid.UUID) error {
	if w.Cap <= 0 {
		return nil
	}
	// An agent's rows and people's rows are counted apart, each against
	// the cap: an agent that fills its side cannot stop a person saving.
	var n int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM memories m WHERE m.tenant_id = $1 AND m.scope_id = $2
		   AND m.subject_user_id IS NOT DISTINCT FROM $3
		   AND (m.expires_at IS NULL OR m.expires_at > now())
		   AND `+memByPerson+` = $4`,
		w.TenantID, scopeID, w.SubjectUserID, !w.Writer.Agent).Scan(&n); err != nil {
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

// EditMemory changes a memory v may change, and records v as its author.
// One it may not change, or that doesn't exist, is ErrMemoryNotFound; so
// is an edit that would leave a standing instruction where v may not
// create one.
func EditMemory(ctx context.Context, pool *pgxpool.Pool, v MemoryViewer, id uuid.UUID, e MemoryEdit) error {
	a := &memArgs{vals: []any{v.TenantID, id}}
	kind := a.add(e.Kind)
	sql := `UPDATE memories m
		   SET content = COALESCE(` + a.add(e.Content) + `, m.content),
		       kind = COALESCE(` + kind + `, m.kind),
		       author_user_id = ` + a.add(v.UserID) + `,
		       name = COALESCE(` + a.add(e.Name) + `, m.name),
		       description = COALESCE(` + a.add(e.Description) + `, m.description),
		       expires_at = CASE WHEN ` + a.add(e.SetExpiry) + ` THEN ` + a.add(e.ExpiresAt) + `::timestamptz ELSE m.expires_at END,
		       updated_at = now()
		  FROM scopes sc
		 WHERE m.tenant_id = $1 AND m.id = $2
		   AND sc.id = m.scope_id AND sc.tenant_id = m.tenant_id
		   AND (` + v.modifySQL(a) + `)`
	if guard := v.feedbackGuardSQL(); guard != "" {
		sql += " AND (COALESCE(" + kind + ", m.kind) IS DISTINCT FROM 'feedback' OR " + guard + ")"
	}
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
