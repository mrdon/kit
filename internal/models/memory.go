package models

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrMemoryNotFound is returned when no memory matches within what the
// caller may see (or change). It never says whether the memory exists in
// some scope the caller can't reach.
var ErrMemoryNotFound = errors.New("memory not found")

// Memory kinds. A row saved before kinds existed has a NULL kind and reads
// as a fact.
const (
	MemoryKindFact      = "fact"
	MemoryKindFeedback  = "feedback"
	MemoryKindReference = "reference"
)

// Memory is one remembered thing. Where it belongs is its scopes row plus,
// for a named agent's memory, AgentUserID and (for "agent + user")
// SubjectUserID; see memory_access.go for who may read and change it.
type Memory struct {
	ID              uuid.UUID
	TenantID        uuid.UUID
	Content         string
	Key             *string
	SourceSessionID *uuid.UUID
	CreatedAt       time.Time
	UpdatedAt       time.Time

	AgentUserID   *uuid.UUID
	SubjectUserID *uuid.UUID
	Kind          string // never empty once scanned: NULL reads as fact
	Name          string
	Description   string
	ExpiresAt     *time.Time
	LastReadAt    *time.Time
	// AuthorUserID is who last wrote it; nil for a row older than the
	// column. AuthorIsAgent marks a named agent as that writer.
	AuthorUserID  *uuid.UUID
	AuthorIsAgent bool

	// Denormalized for display; empty when they don't apply.
	RoleName    string
	ScopeUserID *uuid.UUID
	AgentName   string
	SubjectName string
	AuthorName  string
}

// NotedByAgent names the agent that wrote a memory living in a shared
// scope (tenant or role), or "" when a person wrote it or it is the
// agent's own. People are shown this next to the memory: what an agent
// noted is something to weigh, not something a teammate said.
func (m *Memory) NotedByAgent() string {
	if !m.AuthorIsAgent || m.AgentUserID != nil {
		return ""
	}
	return m.AuthorName
}

// ScopeLabel says where a memory lives, for a tool result or the prompt
// index: "tenant", "role:marketing", "user", "agent:Copywriter" or
// "agent:Inbox Triage, about Don".
func (m *Memory) ScopeLabel() string {
	switch {
	case m.AgentUserID != nil && m.SubjectUserID != nil:
		return fmt.Sprintf("agent:%s, about %s", m.AgentName, m.SubjectName)
	case m.AgentUserID != nil:
		return "agent:" + m.AgentName
	case m.RoleName != "":
		return "role:" + m.RoleName
	case m.ScopeUserID != nil:
		return "user"
	default:
		return "tenant"
	}
}

// memorySelect is the one SELECT every read shares. Callers append their
// own AND clauses; $1 is always the tenant.
const memorySelect = `
	SELECT m.id, m.tenant_id, m.content, m.key, m.source_session_id, m.created_at, m.updated_at,
	       m.agent_user_id, m.subject_user_id, COALESCE(m.kind, 'fact'), COALESCE(m.name, ''),
	       COALESCE(m.description, ''), m.expires_at, m.last_read_at,
	       COALESCE(r.name, ''), sc.user_id, COALESCE(au.display_name, ''), COALESCE(su.display_name, ''),
	       m.author_user_id, COALESCE(wu.is_agent, false), COALESCE(wu.display_name, '')
	FROM memories m
	JOIN scopes sc ON sc.id = m.scope_id AND sc.tenant_id = m.tenant_id
	LEFT JOIN roles r ON r.id = sc.role_id AND r.tenant_id = m.tenant_id
	LEFT JOIN users au ON au.id = m.agent_user_id AND au.tenant_id = m.tenant_id
	LEFT JOIN users su ON su.id = m.subject_user_id AND su.tenant_id = m.tenant_id
	LEFT JOIN users wu ON wu.id = m.author_user_id AND wu.tenant_id = m.tenant_id
	WHERE m.tenant_id = $1`

// memoryAlive hides expired memories from every read.
const memoryAlive = `(m.expires_at IS NULL OR m.expires_at > now())`

// memoryMatches is the full-text match used by search: the body, or the
// name and description the index shows.
const memoryMatches = `(to_tsvector('english', m.content) @@ %[1]s
	OR to_tsvector('english', COALESCE(m.name, '') || ' ' || COALESCE(m.description, '')) @@ %[1]s)`

// ListMemories returns the live memories v may read, narrowed by f, newest
// first. A non-empty query keeps only full-text matches (every word, as
// search always has).
func ListMemories(ctx context.Context, pool *pgxpool.Pool, v MemoryViewer, f MemoryFilter, query string, limit int) ([]Memory, error) {
	query = cleanMemoryQuery(query)
	a := &memArgs{vals: []any{v.TenantID}}
	sql := memorySelect + " AND " + memoryAlive + " AND (" + v.visibleSQL(f, a) + ")"
	if query != "" {
		sql += " AND " + fmt.Sprintf(memoryMatches, "plainto_tsquery('english', "+a.add(query)+")")
	}
	sql += " ORDER BY m.updated_at DESC, m.id LIMIT " + a.add(limit)
	rows, err := pool.Query(ctx, sql, a.vals...)
	if err != nil {
		return nil, fmt.Errorf("listing memories: %w", err)
	}
	defer rows.Close()
	return scanMemories(rows)
}

// RelevantMemories ranks the memories v may read against free text (a
// chat message): any word may match, best match first, and when fewer
// than limit match the newest fill the rest. An empty query is simply the
// newest.
func RelevantMemories(ctx context.Context, pool *pgxpool.Pool, v MemoryViewer, f MemoryFilter, query string, limit int) ([]Memory, error) {
	query = cleanMemoryQuery(query)
	a := &memArgs{vals: []any{v.TenantID}}
	sql := memorySelect + " AND " + memoryAlive + " AND (" + v.visibleSQL(f, a) + ")"
	if query == "" {
		sql += " ORDER BY m.created_at DESC, m.id"
	} else {
		// plainto_tsquery ANDs its lexemes; a whole message never matches
		// that way. Its text form is quoted lexemes joined by '&', so
		// swapping the operator gives the same lexemes ORed.
		q := "(SELECT COALESCE(NULLIF(replace(plainto_tsquery('english', " + a.add(query) +
			")::text, '&', '|'), ''), 'zzzznomatch')::tsquery)"
		sql += " ORDER BY ts_rank(to_tsvector('english', m.content || ' ' || COALESCE(m.name, '') || ' ' || COALESCE(m.description, '')), " +
			q + ") DESC, m.created_at DESC, m.id"
	}
	sql += " LIMIT " + a.add(limit)
	rows, err := pool.Query(ctx, sql, a.vals...)
	if err != nil {
		return nil, fmt.Errorf("ranking memories: %w", err)
	}
	defer rows.Close()
	return scanMemories(rows)
}

// memoryQueryMax bounds the text handed to the full-text parser. A chat
// message can be a pasted document; its first couple of kilobytes say
// what it is about, and a tsquery of thousands of lexemes is slow.
const memoryQueryMax = 2048

// cleanMemoryQuery makes free text safe to bind as a search query:
// Postgres rejects NUL in text, and the query is cut to memoryQueryMax.
func cleanMemoryQuery(q string) string {
	q = strings.ReplaceAll(q, "\x00", " ")
	if len(q) > memoryQueryMax {
		q = strings.ToValidUTF8(q[:memoryQueryMax], "")
	}
	return strings.TrimSpace(q)
}

// MemoryRef names the memory (or memories) a body read wants: an id, or
// an exact name or dedup key within what the reader can see.
type MemoryRef struct {
	ID   *uuid.UUID
	Name string
	Key  string
}

// maxMemoryBodies bounds one get: a name can exist once per visible scope.
const maxMemoryBodies = 10

// ReadMemories returns the bodies ref names among the live memories v may
// read, and stamps last_read_at on them. Nothing matching is
// ErrMemoryNotFound, the same answer as for a memory in someone else's
// scope.
func ReadMemories(ctx context.Context, pool *pgxpool.Pool, v MemoryViewer, f MemoryFilter, ref MemoryRef) ([]Memory, error) {
	a := &memArgs{vals: []any{v.TenantID}}
	sql := memorySelect + " AND " + memoryAlive + " AND (" + v.visibleSQL(f, a) + ")"
	switch {
	case ref.ID != nil:
		sql += " AND m.id = " + a.add(*ref.ID)
	case ref.Name != "":
		sql += " AND lower(m.name) = lower(" + a.add(ref.Name) + ")"
	case ref.Key != "":
		sql += " AND m.key = " + a.add(ref.Key)
	default:
		return nil, ErrMemoryNotFound
	}
	sql += " ORDER BY m.updated_at DESC, m.id LIMIT " + a.add(maxMemoryBodies)
	rows, err := pool.Query(ctx, sql, a.vals...)
	if err != nil {
		return nil, fmt.Errorf("reading memory: %w", err)
	}
	found, err := scanMemories(rows)
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrMemoryNotFound
	}
	ids := make([]uuid.UUID, len(found))
	for i := range found {
		ids[i] = found[i].ID
	}
	if _, err := pool.Exec(ctx,
		`UPDATE memories SET last_read_at = now() WHERE tenant_id = $1 AND id = ANY($2)`, v.TenantID, ids); err != nil {
		return nil, fmt.Errorf("stamping memory read: %w", err)
	}
	return found, nil
}

// SearchMemories searches the memories a person with these roles may read:
// tenant-wide, their roles', their own, and what agents hold about them.
func SearchMemories(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID, roleIDs []uuid.UUID, query string) ([]Memory, error) {
	return ListMemories(ctx, pool, MemoryViewer{TenantID: tenantID, UserID: userID, RoleIDs: roleIDs}, MemoryFilter{}, query, 10)
}

// FindAgentUserID returns the user id of the live named agent with this
// name in the tenant, or uuid.Nil when there is none.
func FindAgentUserID(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, name string) (uuid.UUID, error) {
	var id uuid.UUID
	err := pool.QueryRow(ctx, `
		SELECT u.id
		  FROM users u
		  JOIN agent_profiles p ON p.user_id = u.id AND p.tenant_id = u.tenant_id
		 WHERE u.tenant_id = $1 AND u.is_agent AND p.deleted_at IS NULL
		   AND lower(u.display_name) = lower($2)
	`, tenantID, name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("looking up agent %q: %w", name, err)
	}
	return id, nil
}

func scanMemories(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]Memory, error) {
	var memories []Memory
	for rows.Next() {
		var m Memory
		if err := rows.Scan(&m.ID, &m.TenantID, &m.Content, &m.Key, &m.SourceSessionID, &m.CreatedAt, &m.UpdatedAt,
			&m.AgentUserID, &m.SubjectUserID, &m.Kind, &m.Name, &m.Description, &m.ExpiresAt, &m.LastReadAt,
			&m.RoleName, &m.ScopeUserID, &m.AgentName, &m.SubjectName,
			&m.AuthorUserID, &m.AuthorIsAgent, &m.AuthorName); err != nil {
			return nil, fmt.Errorf("scanning memory: %w", err)
		}
		memories = append(memories, m)
	}
	return memories, rows.Err()
}
