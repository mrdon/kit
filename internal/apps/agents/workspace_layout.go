package agents

// Where kept files sit in a workspace, and which scope each folder under
// keep/ is (docs/agent-sandbox.md, section 3):
//
//	keep/agent/                 the agent's own files
//	keep/agent/users/<user>/    its files about the run's subject user
//	keep/role/<role>/           shared with a role the agent holds
//	keep/role/member/           the role everyone holds; read-only to agents
//	keep/tenant/                shared with everyone; read-only to agents
//	scripts/                    library scripts (phase R4); read-only
//	tmp/                        scratch, thrown away with the sandbox

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

const (
	dirKeep    = "keep"
	dirAgent   = "keep/agent"
	dirUsers   = "keep/agent/users"
	dirRole    = "keep/role"
	dirTenant  = "keep/tenant"
	dirScripts = "scripts"
	dirTmp     = "tmp"
)

// layout maps the folders of one run's workspace to kept-file scopes.
type layout struct {
	agent  filestore.Scope
	tenant filestore.Scope
	// subject is the agent_user scope of the run's subject user, mounted
	// at subjectDir; nil in a run with no subject.
	subject     *filestore.Scope
	subjectDir  string
	subjectName string
	// roles maps a folder name under keep/role/ to its role scope.
	roles map[string]filestore.Scope
	// readOnlyRoles are the role folders an agent may read but not write:
	// the role everyone holds.
	readOnlyRoles map[string]bool
}

// errNotKept marks a path under keep/ that is in no kept folder.
var errNotKept = errors.New("not in a kept folder")

// errReadOnlyDir marks a path the agent can read but never write.
var errReadOnlyDir = errors.New("read-only")

// readOnlyError is errReadOnlyDir with the reason for one folder.
type readOnlyError struct{ why string }

func (e *readOnlyError) Error() string        { return e.why }
func (e *readOnlyError) Is(target error) bool { return target == errReadOnlyDir }

var (
	errTenantReadOnly = &readOnlyError{"keep/tenant/ is read-only to agents; tenant files are written by people"}
	errMemberReadOnly = &readOnlyError{"keep/role/member/ is read-only to agents: it is shared with everyone, and only people write there"}
)

// buildLayout works out the folders for an actor: its own, its subject's,
// one per role it holds, and the tenant's.
func (ws *workspaces) buildLayout(ctx context.Context, a services.FileActor) (*layout, error) {
	c := a.Caller
	l := &layout{
		agent:  filestore.Scope{Kind: filestore.ScopeAgent, ID: c.UserID},
		tenant: filestore.Scope{Kind: filestore.ScopeTenant, ID: c.TenantID},
		roles:  map[string]filestore.Scope{}, readOnlyRoles: map[string]bool{},
	}
	if a.SubjectUserID != nil {
		l.subject = &filestore.Scope{Kind: filestore.ScopeAgentUser, ID: c.UserID, SubjectUserID: a.SubjectUserID}
		l.subjectDir = a.SubjectUserID.String()
		if u, err := models.GetUserByID(ctx, ws.pool, c.TenantID, *a.SubjectUserID); err == nil && u != nil && u.DisplayName != nil {
			l.subjectName = *u.DisplayName
			l.subjectDir = safeDir(*u.DisplayName, a.SubjectUserID.String())
		}
	}
	names, err := ws.files.RoleNames(ctx, c.TenantID, c.RoleIDs)
	if err != nil {
		return nil, err
	}
	// In id order, so a clash between two role names resolves the same
	// way every run.
	for _, id := range c.RoleIDs {
		name, ok := names[id]
		if !ok {
			continue
		}
		dir := safeDir(name, id.String())
		if _, taken := l.roles[dir]; taken {
			dir += "-" + services.ShortID(id.String())
		}
		l.roles[dir] = filestore.Scope{Kind: filestore.ScopeRole, ID: id}
		if name == models.RoleMember {
			l.readOnlyRoles[dir] = true
		}
	}
	return l, nil
}

// safeDir turns a name into one folder name: letters, digits, dot, dash
// and underscore, anything else a dash. A name with nothing usable in it
// becomes fallback.
func safeDir(name, fallback string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	dir := strings.Trim(b.String(), "-.")
	if dir == "" || len(dir) > 80 {
		return fallback
	}
	return dir
}

// roleDirs returns the role folder names, sorted.
func (l *layout) roleDirs() []string {
	dirs := make([]string, 0, len(l.roles))
	for d := range l.roles {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	return dirs
}

// workspacePath is where a kept file sits in the workspace, relative to
// /workspace. ok is false for a file in a scope this layout has no folder
// for.
func (l *layout) workspacePath(f *filestore.File) (string, bool) {
	switch {
	case f.Scope.Same(l.agent):
		return dirAgent + "/" + f.Path, true
	case l.subject != nil && f.Scope.Same(*l.subject):
		return dirUsers + "/" + l.subjectDir + "/" + f.Path, true
	case f.Scope.Same(l.tenant):
		return dirTenant + "/" + f.Path, true
	}
	for dir, sc := range l.roles {
		if f.Scope.Same(sc) {
			return dirRole + "/" + dir + "/" + f.Path, true
		}
	}
	return "", false
}

// resolve maps a workspace path under keep/ to the scope it belongs to
// and the file's path within that scope. The path must already be clean
// (see cleanWorkspacePath). It returns errNotKept for a path in no kept
// folder, and an errReadOnlyDir (with the scope) for a file in a folder
// agents only read: the tenant's, and the everyone role's.
func (l *layout) resolve(p string) (filestore.Scope, string, error) {
	rest, ok := strings.CutPrefix(p, dirKeep+"/")
	if !ok {
		return filestore.Scope{}, "", errNotKept
	}
	top, rest, _ := strings.Cut(rest, "/")
	switch top {
	case "agent":
		return l.resolveAgent(rest)
	case "role":
		dir, file, _ := strings.Cut(rest, "/")
		sc, ok := l.roles[dir]
		if !ok || file == "" {
			return filestore.Scope{}, "", fmt.Errorf("%w: keep/role/%s is not a role you hold", errNotKept, dir)
		}
		if l.readOnlyRoles[dir] {
			return sc, file, errMemberReadOnly
		}
		return sc, file, nil
	case "tenant":
		if rest == "" {
			return filestore.Scope{}, "", errNotKept
		}
		return l.tenant, rest, errTenantReadOnly
	}
	return filestore.Scope{}, "", fmt.Errorf("%w: files are kept only under keep/agent/ and keep/role/<role>/", errNotKept)
}

func (l *layout) resolveAgent(rest string) (filestore.Scope, string, error) {
	if rest == "" {
		return filestore.Scope{}, "", errNotKept
	}
	under, ok := strings.CutPrefix(rest, "users/")
	if !ok && rest != "users" {
		return l.agent, rest, nil
	}
	dir, file, _ := strings.Cut(under, "/")
	if l.subject == nil {
		return filestore.Scope{}, "", fmt.Errorf("%w: keep/agent/users/ is for a run's subject user, and this run has none", errNotKept)
	}
	if dir != l.subjectDir || file == "" {
		return filestore.Scope{}, "", fmt.Errorf("%w: only keep/agent/users/%s/ is kept in this run", errNotKept, l.subjectDir)
	}
	return *l.subject, file, nil
}

// cleanWorkspacePath turns a path a tool was given into one relative to
// /workspace. It accepts /workspace/... and relative paths, and refuses
// anything that leaves the workspace.
func cleanWorkspacePath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("path is required")
	}
	if p == "/workspace" {
		return ".", nil
	}
	if rest, ok := strings.CutPrefix(p, "/workspace/"); ok {
		p = rest
	} else if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path %q is outside the sandbox: use a path under /workspace", p)
	}
	clean := path.Clean(p)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path %q is outside the sandbox: use a path under /workspace", p)
	}
	return clean, nil
}

// readOnlyDirs are the workspace folders this run may read but not
// write, for the chmod that tells its code so and for refusing a write.
func (l *layout) readOnlyDirs() []string {
	dirs := []string{dirTenant, dirScripts}
	for _, d := range l.roleDirs() {
		if l.readOnlyRoles[d] {
			dirs = append(dirs, dirRole+"/"+d)
		}
	}
	return dirs
}

// readOnlyPath reports whether a workspace path is in a folder the agent
// may not write.
func (l *layout) readOnlyPath(p string) bool {
	for _, dir := range l.readOnlyDirs() {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}
