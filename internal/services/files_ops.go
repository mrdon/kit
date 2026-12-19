package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/models"
)

// FileRef names a kept file (or, with no Path, a scope) the way a tool
// call does: by id, or by scope and path.
type FileRef struct {
	FileID string
	// Scope is agent, agent_user, role or tenant.
	Scope string
	Agent string // name or id; defaults to the caller when it is an agent
	User  string // name or id, for agent_user; defaults to the run's subject, or the caller
	Role  string // role name, for role
	Path  string
}

// KeptFile is a file with its scope spelled out for a reader.
type KeptFile struct {
	filestore.File
	// ScopeLabel says whose it is, e.g. "role marketing".
	ScopeLabel string
}

// resolveScope turns the scope part of a ref into a filestore.Scope. It
// does not check access.
func (s *FileService) resolveScope(ctx context.Context, a FileActor, ref FileRef) (filestore.Scope, error) {
	c := a.Caller
	kind := filestore.ScopeKind(strings.ToLower(strings.TrimSpace(ref.Scope)))
	if kind == "" && c.AgentUser {
		kind = filestore.ScopeAgent
	}
	switch kind {
	case filestore.ScopeTenant:
		return filestore.Scope{Kind: kind, ID: c.TenantID}, nil
	case filestore.ScopeRole:
		if strings.TrimSpace(ref.Role) == "" {
			return filestore.Scope{}, errors.New("role is required for scope role")
		}
		id, err := ResolveRoleID(ctx, s.pool, c.TenantID, strings.TrimSpace(ref.Role))
		if err != nil {
			return filestore.Scope{}, err
		}
		return filestore.Scope{Kind: kind, ID: id}, nil
	case filestore.ScopeAgent, filestore.ScopeAgentUser:
		return s.resolveAgentScope(ctx, a, kind, ref)
	}
	return filestore.Scope{}, errors.New("scope must be agent, agent_user, role or tenant")
}

func (s *FileService) resolveAgentScope(ctx context.Context, a FileActor, kind filestore.ScopeKind, ref FileRef) (filestore.Scope, error) {
	c := a.Caller
	users := &UserService{pool: s.pool}
	sc := filestore.Scope{Kind: kind, ID: c.UserID}
	switch {
	case strings.TrimSpace(ref.Agent) != "":
		u, err := users.Resolve(ctx, c, ref.Agent)
		if err != nil || u == nil || !u.IsAgent {
			return sc, fmt.Errorf("agent %q: %w", ref.Agent, ErrNotFound)
		}
		sc.ID = u.ID
	case !c.AgentUser:
		return sc, errors.New("agent is required: the name of the agent whose files these are")
	}
	if kind == filestore.ScopeAgent {
		return sc, nil
	}
	switch {
	case strings.TrimSpace(ref.User) != "":
		u, err := users.Resolve(ctx, c, ref.User)
		if err != nil || u == nil {
			return sc, fmt.Errorf("user %q: %w", ref.User, ErrNotFound)
		}
		sc.SubjectUserID = &u.ID
	case c.AgentUser:
		if a.SubjectUserID == nil {
			return sc, errors.New("this run has no subject user, so it has no per-user files")
		}
		sc.SubjectUserID = a.SubjectUserID
	default:
		sc.SubjectUserID = &c.UserID
	}
	return sc, nil
}

// find loads the file a ref names and checks the actor may read it. A
// file the actor can't read is reported as not found.
func (s *FileService) find(ctx context.Context, a FileActor, ref FileRef, withDeleted bool) (*filestore.File, error) {
	if !usable(a) {
		return nil, ErrForbidden
	}
	tenantID := a.Caller.TenantID
	if id := strings.TrimSpace(ref.FileID); id != "" {
		fileID, err := uuid.Parse(id)
		if err != nil {
			return nil, errors.New("file_id must be a UUID (see list_kept_files)")
		}
		f, err := s.store.GetByID(ctx, tenantID, fileID)
		if err != nil {
			return nil, notFound(err)
		}
		if read, _ := access(a, f.Scope); !read || (f.DeletedAt != nil && !withDeleted) {
			return nil, ErrNotFound
		}
		return f, nil
	}
	sc, err := s.resolveScope(ctx, a, ref)
	if err != nil {
		return nil, err
	}
	if read, _ := access(a, sc); !read {
		return nil, ErrForbidden
	}
	path, err := filestore.CleanPath(ref.Path)
	if err != nil {
		return nil, err
	}
	f, err := s.store.Get(ctx, tenantID, sc, path)
	return f, notFound(err)
}

func notFound(err error) error {
	if errors.Is(err, filestore.ErrFileNotFound) || errors.Is(err, filestore.ErrBlobNotFound) {
		return ErrNotFound
	}
	return err
}

// List returns the live files the actor can read: all of them, or with a
// scope in ref, that scope's.
func (s *FileService) List(ctx context.Context, a FileActor, ref FileRef) ([]KeptFile, error) {
	if !usable(a) {
		return nil, ErrForbidden
	}
	var scopes []filestore.Scope
	if strings.TrimSpace(ref.Scope) == "" {
		var err error
		if scopes, err = s.VisibleScopes(ctx, a); err != nil {
			return nil, err
		}
	} else {
		sc, err := s.resolveScope(ctx, a, ref)
		if err != nil {
			return nil, err
		}
		if read, _ := access(a, sc); !read {
			return nil, ErrForbidden
		}
		scopes = []filestore.Scope{sc}
	}
	files, err := s.store.List(ctx, a.Caller.TenantID, scopes)
	if err != nil {
		return nil, err
	}
	names := s.newNamer(a.Caller.TenantID)
	out := make([]KeptFile, 0, len(files))
	for _, f := range files {
		out = append(out, KeptFile{File: f, ScopeLabel: names.scope(ctx, f.Scope)})
	}
	return out, nil
}

// Get returns a file and the bytes of its current version, or of the
// version named.
func (s *FileService) Get(ctx context.Context, a FileActor, ref FileRef, versionID string) (*KeptFile, []byte, error) {
	f, err := s.find(ctx, a, ref, false)
	if err != nil {
		return nil, nil, err
	}
	sum := f.SHA256
	if v := strings.TrimSpace(versionID); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			return nil, nil, errors.New("version_id must be a UUID (see get_file_history)")
		}
		ver, err := s.store.GetVersion(ctx, f.TenantID, f.ID, id)
		if err != nil {
			return nil, nil, notFound(err)
		}
		sum = ver.SHA256
	}
	if sum == "" {
		return nil, nil, ErrNotFound
	}
	data, err := s.store.Read(ctx, f.TenantID, sum)
	if err != nil {
		return nil, nil, notFound(err)
	}
	return &KeptFile{File: *f, ScopeLabel: s.newNamer(f.TenantID).scope(ctx, f.Scope)}, data, nil
}

// ReadCurrent returns the bytes of a listed file's current version, after
// checking the actor may read it. The run path uses it to load a
// workspace.
func (s *FileService) ReadCurrent(ctx context.Context, a FileActor, f *filestore.File) ([]byte, error) {
	if read, _ := access(a, f.Scope); !read || f.TenantID != a.Caller.TenantID {
		return nil, ErrForbidden
	}
	return s.store.Read(ctx, f.TenantID, f.SHA256)
}

// Put saves bytes at a path as a new version, creating the file if the
// path is free.
func (s *FileService) Put(ctx context.Context, a FileActor, ref FileRef, data []byte, note *string) (*filestore.WriteResult, error) {
	if !usable(a) {
		return nil, ErrForbidden
	}
	sc, err := s.resolveScope(ctx, a, ref)
	if err != nil {
		return nil, err
	}
	path, err := s.checkWrite(ctx, a, sc, ref.Path, data)
	if err != nil {
		return nil, err
	}
	return s.store.Write(ctx, filestore.WriteInput{
		TenantID: a.Caller.TenantID, Scope: sc, Path: path, Data: data, Note: note,
		RunID: a.RunID, CreatedBy: &a.Caller.UserID,
	})
}

// SaveFromRun is Put for an agent run's sync-back: the scope is already
// resolved, and the save is checked against the version the run started
// from. If the file moved meanwhile, the bytes are kept beside it as
// <path><conflictSuffix>; see filestore.WriteInput.
func (s *FileService) SaveFromRun(ctx context.Context, a FileActor, sc filestore.Scope, path string, data []byte, base *uuid.UUID, conflictSuffix string) (*filestore.WriteResult, error) {
	if !usable(a) || a.RunID == nil {
		return nil, ErrForbidden
	}
	clean, err := s.checkWrite(ctx, a, sc, path, data)
	if err != nil {
		return nil, err
	}
	return s.store.Write(ctx, filestore.WriteInput{
		TenantID: a.Caller.TenantID, Scope: sc, Path: clean, Data: data,
		RunID: a.RunID, CreatedBy: &a.Caller.UserID,
		CheckBase: true, BaseVersionID: base, ConflictSuffix: conflictSuffix,
	})
}

// SetNote replaces the note on a file the actor may write.
func (s *FileService) SetNote(ctx context.Context, a FileActor, sc filestore.Scope, path, note string) error {
	if _, write := access(a, sc); !write {
		return ErrForbidden
	}
	clean, err := filestore.CleanPath(path)
	if err != nil {
		return err
	}
	f, err := s.store.Get(ctx, a.Caller.TenantID, sc, clean)
	if err != nil {
		return notFound(err)
	}
	return notFound(s.store.SetNote(ctx, f.TenantID, f.ID, strings.TrimSpace(note)))
}

// NoteNewFiles gives note to the files the actor's run created and left
// without one, and returns them.
func (s *FileService) NoteNewFiles(ctx context.Context, a FileActor, note string) ([]filestore.File, error) {
	if !usable(a) || a.RunID == nil {
		return nil, ErrForbidden
	}
	return s.store.NoteNewFiles(ctx, a.Caller.TenantID, *a.RunID, note)
}

// History returns a file (deleted or not) and its versions, newest first.
func (s *FileService) History(ctx context.Context, a FileActor, ref FileRef) (*KeptFile, []filestore.Version, error) {
	f, err := s.find(ctx, a, ref, true)
	if err != nil {
		return nil, nil, err
	}
	versions, err := s.store.History(ctx, f.TenantID, f.ID)
	if err != nil {
		return nil, nil, err
	}
	return &KeptFile{File: *f, ScopeLabel: s.newNamer(f.TenantID).scope(ctx, f.Scope)}, versions, nil
}

// Delete soft-deletes a file the actor may write. Its history stays until
// pruning.
func (s *FileService) Delete(ctx context.Context, a FileActor, ref FileRef) (*KeptFile, error) {
	f, err := s.find(ctx, a, ref, false)
	if err != nil {
		return nil, err
	}
	if _, write := access(a, f.Scope); !write {
		return nil, fmt.Errorf("%s files are %w for you", f.Scope.Kind, ErrFileReadOnly)
	}
	if err := s.store.Delete(ctx, f.TenantID, f.ID, &a.Caller.UserID); err != nil {
		return nil, notFound(err)
	}
	return &KeptFile{File: *f, ScopeLabel: s.newNamer(f.TenantID).scope(ctx, f.Scope)}, nil
}

// Prune is one tenant's kept-file housekeeping; see filestore.Store.Prune.
func (s *FileService) Prune(ctx context.Context, tenantID uuid.UUID, now time.Time) (filestore.PruneResult, error) {
	return s.store.Prune(ctx, tenantID, now)
}

// namer turns scope ids into names for display, remembering what it has
// looked up.
type namer struct {
	s        *FileService
	tenantID uuid.UUID
	users    map[uuid.UUID]string
	roles    map[uuid.UUID]string
}

func (s *FileService) newNamer(tenantID uuid.UUID) *namer {
	return &namer{s: s, tenantID: tenantID, users: map[uuid.UUID]string{}}
}

func (n *namer) user(ctx context.Context, id uuid.UUID) string {
	if name, ok := n.users[id]; ok {
		return name
	}
	name := id.String()
	if u, err := models.GetUserByID(ctx, n.s.pool, n.tenantID, id); err == nil && u != nil && u.DisplayName != nil {
		name = *u.DisplayName
	}
	n.users[id] = name
	return name
}

func (n *namer) role(ctx context.Context, id uuid.UUID) string {
	if n.roles == nil {
		n.roles = map[uuid.UUID]string{}
		if roles, err := models.ListRoles(ctx, n.s.pool, n.tenantID); err == nil {
			for _, r := range roles {
				n.roles[r.ID] = r.Name
			}
		}
	}
	if name, ok := n.roles[id]; ok {
		return name
	}
	return id.String()
}

func (n *namer) scope(ctx context.Context, sc filestore.Scope) string {
	switch sc.Kind {
	case filestore.ScopeAgent:
		return "agent " + n.user(ctx, sc.ID)
	case filestore.ScopeAgentUser:
		who := "?"
		if sc.SubjectUserID != nil {
			who = n.user(ctx, *sc.SubjectUserID)
		}
		return fmt.Sprintf("agent %s, about %s", n.user(ctx, sc.ID), who)
	case filestore.ScopeRole:
		return "role " + n.role(ctx, sc.ID)
	case filestore.ScopeTenant:
		return "tenant (everyone)"
	}
	return string(sc.Kind)
}

// RoleNames returns the names of the given roles, for laying out a
// workspace. Roles that no longer exist are left out.
func (s *FileService) RoleNames(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	roles, err := models.ListRoles(ctx, s.pool, tenantID)
	if err != nil {
		return nil, fmt.Errorf("listing roles: %w", err)
	}
	out := map[uuid.UUID]string{}
	for _, r := range roles {
		for _, id := range ids {
			if r.ID == id {
				out[id] = r.Name
			}
		}
	}
	return out, nil
}
