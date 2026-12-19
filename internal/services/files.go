package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/models"
)

// FileService is the one door to kept files (docs/agent-sandbox.md,
// sections 3 and 4): every read and write, by a person, an agent's tool
// call or an agent run's sync-back, is authorized here.
//
// Who may do what, by scope:
//
//	scope       person                               agent (users.is_agent)
//	agent       admins: read, write, delete          its own only: read, write, delete
//	agent_user  the subject user only (not admins):  its own, and only in a run whose
//	            read, write, delete                  subject is that user: read, write, delete
//	role        holders of the role, and admins:     roles it holds: read, write, delete
//	            read, write, delete
//	tenant      everyone reads; admins write/delete  read only
//
// Devices and the website widget get nothing. Default deny: a scope not
// matched above is invisible.
type FileService struct {
	pool  *pgxpool.Pool
	store *filestore.Store
	// Limits are the caps in force; tests lower them.
	Limits FileLimits
}

// FileLimits are the caps on kept files.
type FileLimits struct {
	// MaxFileBytes caps one file.
	MaxFileBytes int64
	// ScopeBytes and ScopeFiles cap what one scope holds in live files.
	ScopeBytes int64
	ScopeFiles int
	// TenantBytes caps everything a tenant stores, old versions included.
	TenantBytes int64
	// RunFiles and RunBytes cap what one agent run may save.
	RunFiles int
	RunBytes int64
}

// DefaultFileLimits are the caps in production.
func DefaultFileLimits() FileLimits {
	return FileLimits{
		MaxFileBytes: filestore.MaxFileBytes,
		ScopeBytes:   250 << 20,
		ScopeFiles:   2000,
		TenantBytes:  2 << 30,
		RunFiles:     200,
		RunBytes:     100 << 20,
	}
}

// NewFileService returns the service on Postgres.
func NewFileService(pool *pgxpool.Pool) *FileService {
	return &FileService{pool: pool, store: filestore.New(pool), Limits: DefaultFileLimits()}
}

// FileActor is who is touching kept files: the caller, and for an agent
// inside a run, the run and its subject user.
type FileActor struct {
	Caller *Caller
	// SubjectUserID is the subject of the agent run the caller is in; nil
	// outside a run, or in a run with no subject.
	SubjectUserID *uuid.UUID
	// RunID is the agent run making the call; versions it saves carry it.
	RunID *uuid.UUID
}

// Errors a write can be refused with.
var (
	// ErrFileQuota is returned when a save would go over a cap.
	ErrFileQuota = errors.New("over the kept-file quota")
	// ErrFileSecret is returned when a file looks like it holds a secret.
	ErrFileSecret = errors.New("file looks like it holds a secret")
	// ErrFileReadOnly is returned when the actor can see a scope but not
	// write it.
	ErrFileReadOnly = errors.New("read-only")
)

// ActorFor builds the actor for a tool call. jobID is the job the call
// runs under, when there is one: for a named agent it finds the run, and
// with it the run's subject user.
func (s *FileService) ActorFor(ctx context.Context, c *Caller, jobID *uuid.UUID) FileActor {
	a := FileActor{Caller: c}
	if c == nil || !c.AgentUser || jobID == nil {
		return a
	}
	var runID uuid.UUID
	var subject *uuid.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT id, on_behalf_of FROM agent_runs
		WHERE tenant_id = $1 AND job_id = $2 AND agent_user_id = $3
		ORDER BY created_at DESC LIMIT 1`, c.TenantID, *jobID, c.UserID).Scan(&runID, &subject)
	if err != nil {
		// No run found (or a failed lookup) means no run and no subject:
		// the narrower answer.
		return a
	}
	a.RunID, a.SubjectUserID = &runID, subject
	return a
}

// usable reports whether the actor is something that can hold kept files
// at all: a person, or a job acting as its owner.
func usable(a FileActor) bool {
	c := a.Caller
	return c != nil && c.TenantID != uuid.Nil && c.UserID != uuid.Nil &&
		(c.IsUser() || c.Kind == CallerAgent)
}

// access is the whole authorization rule; see the table on FileService.
func access(a FileActor, sc filestore.Scope) (read, write bool) {
	if !usable(a) {
		return false, false
	}
	c := a.Caller
	if c.AgentUser {
		return agentAccess(a, sc)
	}
	switch sc.Kind {
	case filestore.ScopeAgent:
		return c.IsAdmin, c.IsAdmin
	case filestore.ScopeAgentUser:
		mine := sc.SubjectUserID != nil && *sc.SubjectUserID == c.UserID
		return mine, mine
	case filestore.ScopeRole:
		ok := c.IsAdmin || slices.Contains(c.RoleIDs, sc.ID)
		return ok, ok
	case filestore.ScopeTenant:
		return sc.ID == c.TenantID, sc.ID == c.TenantID && c.IsAdmin
	}
	return false, false
}

func agentAccess(a FileActor, sc filestore.Scope) (read, write bool) {
	c := a.Caller
	switch sc.Kind {
	case filestore.ScopeAgent:
		ok := sc.ID == c.UserID
		return ok, ok
	case filestore.ScopeAgentUser:
		ok := sc.ID == c.UserID && a.SubjectUserID != nil && sc.SubjectUserID != nil &&
			*sc.SubjectUserID == *a.SubjectUserID
		return ok, ok
	case filestore.ScopeRole:
		ok := slices.Contains(c.RoleIDs, sc.ID)
		return ok, ok
	case filestore.ScopeTenant:
		return sc.ID == c.TenantID, false
	}
	return false, false
}

// VisibleScopes lists every scope the actor can read, for a listing.
func (s *FileService) VisibleScopes(ctx context.Context, a FileActor) ([]filestore.Scope, error) {
	if !usable(a) {
		return nil, nil
	}
	c := a.Caller
	scopes := []filestore.Scope{{Kind: filestore.ScopeTenant, ID: c.TenantID}}
	roleIDs := c.RoleIDs
	if c.IsAdmin && !c.AgentUser {
		roles, err := models.ListRoles(ctx, s.pool, c.TenantID)
		if err != nil {
			return nil, fmt.Errorf("listing roles: %w", err)
		}
		roleIDs = nil
		for _, r := range roles {
			roleIDs = append(roleIDs, r.ID)
		}
	}
	for _, id := range roleIDs {
		scopes = append(scopes, filestore.Scope{Kind: filestore.ScopeRole, ID: id})
	}
	if c.AgentUser {
		scopes = append(scopes, filestore.Scope{Kind: filestore.ScopeAgent, ID: c.UserID})
		if a.SubjectUserID != nil {
			scopes = append(scopes, filestore.Scope{Kind: filestore.ScopeAgentUser, ID: c.UserID, SubjectUserID: a.SubjectUserID})
		}
		return scopes, nil
	}
	used, err := s.store.ScopesInUse(ctx, c.TenantID)
	if err != nil {
		return nil, err
	}
	for _, sc := range used {
		if sc.Kind != filestore.ScopeAgent && sc.Kind != filestore.ScopeAgentUser {
			continue
		}
		if read, _ := access(a, sc); read {
			scopes = append(scopes, sc)
		}
	}
	return scopes, nil
}

// reservedAgentPrefix is where an agent's per-user files appear in its
// workspace (keep/agent/users/<user>/). An agent-scope file can't live
// there, or it would shadow them.
const reservedAgentPrefix = "users/"

// checkWrite is everything a save must pass before any byte is stored.
func (s *FileService) checkWrite(ctx context.Context, a FileActor, sc filestore.Scope, path string, data []byte) (string, error) {
	read, write := access(a, sc)
	switch {
	case !read:
		return "", ErrForbidden
	case !write:
		return "", fmt.Errorf("%s files are %w for you", sc.Kind, ErrFileReadOnly)
	}
	clean, err := filestore.CleanPath(path)
	if err != nil {
		return "", err
	}
	if sc.Kind == filestore.ScopeAgent && (strings.HasPrefix(clean, reservedAgentPrefix) || clean == "users") {
		return "", errors.New("an agent's own files can't be under users/: that folder holds its files about one person")
	}
	if int64(len(data)) > s.Limits.MaxFileBytes {
		return "", fmt.Errorf("file is %s, over the %s cap for one file: %w",
			FormatBytes(int64(len(data))), FormatBytes(s.Limits.MaxFileBytes), ErrFileQuota)
	}
	if what := secretIn(clean, data); what != "" {
		return "", fmt.Errorf("%w (%s). Kit does not keep secrets in files: put it in the vault instead (start_add_secret)",
			ErrFileSecret, what)
	}
	return clean, s.checkQuota(ctx, a, sc, clean, int64(len(data)))
}

func (s *FileService) checkQuota(ctx context.Context, a FileActor, sc filestore.Scope, path string, size int64) error {
	tenantID := a.Caller.TenantID
	bytes, count, err := s.store.ScopeUsage(ctx, tenantID, sc)
	if err != nil {
		return err
	}
	// Replacing a file frees what it held.
	adding := 1
	if old, err := s.store.Get(ctx, tenantID, sc, path); err == nil {
		bytes -= old.Size
		adding = 0
	}
	if bytes+size > s.Limits.ScopeBytes || count+adding > s.Limits.ScopeFiles {
		return fmt.Errorf("this would take the %s scope over its limit (%s, %d files): %w",
			sc.Kind, FormatBytes(s.Limits.ScopeBytes), s.Limits.ScopeFiles, ErrFileQuota)
	}
	total, err := s.store.TenantUsage(ctx, tenantID)
	if err != nil {
		return err
	}
	if total+size > s.Limits.TenantBytes {
		return fmt.Errorf("this would take the workspace over its %s of kept files: %w",
			FormatBytes(s.Limits.TenantBytes), ErrFileQuota)
	}
	if a.RunID == nil {
		return nil
	}
	n, saved, err := s.store.RunUsage(ctx, tenantID, *a.RunID)
	if err != nil {
		return err
	}
	if n+1 > s.Limits.RunFiles || saved+size > s.Limits.RunBytes {
		return fmt.Errorf("one run may keep at most %d files and %s: %w",
			s.Limits.RunFiles, FormatBytes(s.Limits.RunBytes), ErrFileQuota)
	}
	return nil
}

// FormatBytes renders a size for a person.
func FormatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
