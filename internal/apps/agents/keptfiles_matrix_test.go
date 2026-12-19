package agents

// The kept-file access matrix, checked cell by cell through the one
// function both tool surfaces call (services.FileService.FileToolCall).

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/services"
)

type matrixActor struct {
	name  string
	actor services.FileActor
	// can maps a scope name to what the actor may do there: "rw", "r" or "".
	can map[string]string
}

type matrixScope struct {
	scope filestore.Scope
	ref   map[string]any
}

// matrixScopes is one scope of each kind, with the tool arguments that
// name it.
func (w *world) matrixScopes(agentA uuid.UUID) map[string]matrixScope {
	return map[string]matrixScope{
		"agent A": {
			filestore.Scope{Kind: filestore.ScopeAgent, ID: agentA},
			map[string]any{"scope": "agent", "agent": "Agent A"},
		},
		"agent A about Maya": {
			filestore.Scope{Kind: filestore.ScopeAgentUser, ID: agentA, SubjectUserID: &w.maya.UserID},
			map[string]any{"scope": "agent_user", "agent": "Agent A", "user": "Maya Marketing"},
		},
		"role marketing": {
			filestore.Scope{Kind: filestore.ScopeRole, ID: w.roleID(roleMarketing)},
			map[string]any{"scope": "role", "role": roleMarketing},
		},
		"role kitchen": {
			filestore.Scope{Kind: filestore.ScopeRole, ID: w.roleID("kitchen")},
			map[string]any{"scope": "role", "role": "kitchen"},
		},
		"tenant": {
			filestore.Scope{Kind: filestore.ScopeTenant, ID: w.tenant.ID},
			map[string]any{"scope": "tenant"},
		},
	}
}

func TestKeptFiles_AccessMatrix(t *testing.T) {
	w := newWorld(t)
	a := w.agent("Agent A") // holds marketing
	b := w.agent("Agent B") // moved to kitchen below
	if _, err := w.svc.SetRoles(w.ctx, w.admin, "Agent B", []string{"kitchen"}); err != nil {
		t.Fatalf("setting roles: %v", err)
	}
	agentIn := func(id uuid.UUID, subject *services.Caller) services.FileActor {
		act := services.FileActor{Caller: w.agentCaller(id)}
		if subject != nil {
			act.SubjectUserID = &subject.UserID
		}
		return act
	}

	// One seeded file per scope, written straight to the store.
	scopes := w.matrixScopes(a.UserID)
	store := filestore.New(w.pool)
	for name, sc := range scopes {
		if _, err := store.Write(w.ctx, filestore.WriteInput{
			TenantID: w.tenant.ID, Scope: sc.scope, Path: "seed.md", Data: []byte("seed of " + name),
		}); err != nil {
			t.Fatalf("seeding %s: %v", name, err)
		}
	}

	actors := []matrixActor{
		{"admin (person)", services.FileActor{Caller: w.admin}, map[string]string{
			"agent A": "rw", "agent A about Maya": "", "role marketing": "rw", "role kitchen": "rw", "tenant": "rw"}},
		{"Maya (person, marketing)", services.FileActor{Caller: w.maya}, map[string]string{
			"agent A": "", "agent A about Maya": "rw", "role marketing": "rw", "role kitchen": "", "tenant": "r"}},
		{"Omar (person, no role)", services.FileActor{Caller: w.omar}, map[string]string{
			"agent A": "", "agent A about Maya": "", "role marketing": "", "role kitchen": "", "tenant": "r"}},
		{"agent A in a run for Maya", agentIn(a.UserID, w.maya), map[string]string{
			"agent A": "rw", "agent A about Maya": "rw", "role marketing": "rw", "role kitchen": "", "tenant": "r"}},
		{"agent A in a run with no subject", agentIn(a.UserID, nil), map[string]string{
			"agent A": "rw", "agent A about Maya": "", "role marketing": "rw", "role kitchen": "", "tenant": "r"}},
		{"agent A in a run for Omar", agentIn(a.UserID, w.omar), map[string]string{
			"agent A": "rw", "agent A about Maya": "", "role marketing": "rw", "role kitchen": "", "tenant": "r"}},
		{"agent B (kitchen)", agentIn(b.UserID, w.maya), map[string]string{
			"agent A": "", "agent A about Maya": "", "role marketing": "", "role kitchen": "rw", "tenant": "r"}},
	}
	for _, act := range actors {
		listing, err := w.svc.work.files.FileToolCall(w.ctx, act.actor, "list_kept_files", map[string]any{})
		if err != nil {
			t.Fatalf("%s listing: %v", act.name, err)
		}
		for name, sc := range scopes {
			w.checkMatrixCell(act, name, sc, listing)
		}
	}
}

// checkMatrixCell tries every operation one actor could attempt on one
// scope and compares each answer with the matrix.
func (w *world) checkMatrixCell(act matrixActor, name string, sc matrixScope, listing string) {
	t := w.t
	t.Helper()
	files, store := w.svc.work.files, filestore.New(w.pool)
	can := act.can[name]
	read, write := strings.Contains(can, "r"), strings.Contains(can, "w")
	cell := act.name + " / " + name
	call := func(tool string, extra map[string]any) (string, error) {
		args := map[string]any{}
		maps.Copy(args, sc.ref)
		maps.Copy(args, extra)
		return files.FileToolCall(w.ctx, act.actor, tool, args)
	}

	out, err := call("get_kept_file", map[string]any{"path": "seed.md"})
	if (err == nil) != read || (read && !strings.Contains(out, "seed of "+name)) {
		t.Errorf("%s: read allowed = %v, want %v (%v)", cell, err == nil, read, err)
	}
	if _, err := call("get_file_history", map[string]any{"path": "seed.md"}); (err == nil) != read {
		t.Errorf("%s: history allowed = %v, want %v (%v)", cell, err == nil, read, err)
	}
	if got := strings.Contains(listing, scopeListingMark(name)); got != read {
		t.Errorf("%s: listed = %v, want %v\n%s", cell, got, read, listing)
	}

	mine := "by-" + strings.ReplaceAll(strings.ReplaceAll(act.name, " ", "-"), ",", "") + ".md"
	if _, err = call("put_kept_file", map[string]any{"path": mine, "content": "written"}); (err == nil) != write {
		t.Errorf("%s: write allowed = %v, want %v (%v)", cell, err == nil, write, err)
	}
	if _, statErr := store.Get(w.ctx, w.tenant.ID, sc.scope, mine); (statErr == nil) != write {
		t.Errorf("%s: file written = %v, want %v", cell, statErr == nil, write)
	}
	// Overwriting and deleting what is already there follow the same rule.
	target := "seed.md"
	if write {
		target = mine // delete our own, leave the seed for the next actor
	} else if _, err = call("put_kept_file", map[string]any{"path": "seed.md", "content": "defaced"}); err == nil {
		t.Errorf("%s: overwrote a file it may not write", cell)
	}
	if _, err = call("delete_kept_file", map[string]any{"path": target}); (err == nil) != write {
		t.Errorf("%s: delete allowed = %v, want %v (%v)", cell, err == nil, write, err)
	}
	seed, err := store.Get(w.ctx, w.tenant.ID, sc.scope, "seed.md")
	if err != nil || seed.SHA256 != filestore.Hash([]byte("seed of "+name)) {
		t.Fatalf("%s: the seeded file was changed or deleted (%v)", cell, err)
	}
	// By id, with no scope named, is the same answer.
	_, err = files.FileToolCall(w.ctx, act.actor, "get_kept_file", map[string]any{"file_id": seed.ID.String()})
	if (err == nil) != read {
		t.Errorf("%s: read by id allowed = %v, want %v", cell, err == nil, read)
	}
	_, err = files.FileToolCall(w.ctx, act.actor, "delete_kept_file", map[string]any{"file_id": seed.ID.String()})
	if err == nil && !write {
		t.Errorf("%s: deleted by id a file it may not write", cell)
	}
	if write && err == nil { // put the seed back for the next actor
		if _, err := store.Write(w.ctx, filestore.WriteInput{
			TenantID: w.tenant.ID, Scope: sc.scope, Path: "seed.md", Data: []byte("seed of " + name),
		}); err != nil {
			t.Fatalf("%s: restoring the seed: %v", cell, err)
		}
	}
}

// scopeListingMark is how list_kept_files heads each scope's group.
func scopeListingMark(name string) string {
	switch name {
	case "agent A":
		return "agent Agent A (scope agent)"
	case "agent A about Maya":
		return "agent Agent A, about Maya Marketing"
	case "role marketing":
		return "role marketing"
	case "role kitchen":
		return "role kitchen"
	}
	return "tenant (everyone)"
}

func (w *world) roleID(name string) uuid.UUID {
	w.t.Helper()
	id, err := services.ResolveRoleID(w.ctx, w.pool, w.tenant.ID, name)
	if err != nil {
		w.t.Fatalf("resolving role %s: %v", name, err)
	}
	return id
}

// A device, the website widget and a caller with no identity hold no
// kept files and see none.
func TestKeptFiles_NonPeopleGetNothing(t *testing.T) {
	w := newWorld(t)
	files := w.svc.work.files
	if _, err := files.Put(w.ctx, services.FileActor{Caller: w.admin},
		services.FileRef{Scope: "tenant", Path: "policy.md"}, []byte("house rules"), nil); err != nil {
		t.Fatalf("seeding: %v", err)
	}
	for name, c := range map[string]*services.Caller{
		"nil caller":   nil,
		"no identity":  {TenantID: w.tenant.ID, IsAdmin: true},
		"device":       {Kind: services.CallerDevice, TenantID: w.tenant.ID, UserID: uuid.New()},
		"other tenant": {Kind: services.CallerUser, TenantID: uuid.New(), UserID: w.admin.UserID, IsAdmin: true},
	} {
		act := services.FileActor{Caller: c}
		if out, err := files.FileToolCall(w.ctx, act, "list_kept_files", map[string]any{}); err == nil && strings.Contains(out, "policy.md") {
			t.Errorf("%s listed a tenant file: %s", name, out)
		}
		if _, err := files.FileToolCall(w.ctx, act, "get_kept_file", map[string]any{"scope": "tenant", "path": "policy.md"}); err == nil {
			t.Errorf("%s read a tenant file", name)
		}
		if _, err := files.FileToolCall(w.ctx, act, "put_kept_file", map[string]any{"scope": "tenant", "path": "x.md", "content": "x"}); err == nil {
			t.Errorf("%s wrote a tenant file", name)
		}
	}
}

func TestKeptFiles_CapsQuotasAndSecrets(t *testing.T) {
	w := newWorld(t)
	files := w.svc.work.files
	limits := files.Limits
	t.Cleanup(func() { files.Limits = limits })
	admin := services.FileActor{Caller: w.admin}
	put := func(scope, path string, data []byte) error {
		ref := services.FileRef{Scope: scope, Path: path}
		if scope == "role" {
			ref.Role = roleMarketing
		}
		_, err := files.Put(w.ctx, admin, ref, data, nil)
		return err
	}

	files.Limits.MaxFileBytes = 100
	if err := put("tenant", "big.bin", make([]byte, 101)); !errors.Is(err, services.ErrFileQuota) {
		t.Errorf("a file over the per-file cap: %v, want a quota error", err)
	}
	if err := put("tenant", "fits.bin", make([]byte, 100)); err != nil {
		t.Errorf("a file at the cap: %v", err)
	}

	files.Limits = limits
	files.Limits.ScopeFiles = 2
	if err := put("role", "one.md", []byte("1")); err != nil {
		t.Fatalf("first file: %v", err)
	}
	if err := put("role", "two.md", []byte("2")); err != nil {
		t.Fatalf("second file: %v", err)
	}
	if err := put("role", "three.md", []byte("3")); !errors.Is(err, services.ErrFileQuota) {
		t.Errorf("third file in a scope capped at two: %v, want a quota error", err)
	}
	if err := put("role", "two.md", []byte("2 again, longer")); err != nil {
		t.Errorf("a new version of an existing file is not a new file: %v", err)
	}

	files.Limits = limits
	files.Limits.ScopeBytes = 40
	if err := put("role", "four.md", make([]byte, 60)); !errors.Is(err, services.ErrFileQuota) {
		t.Errorf("over the scope's byte quota: %v, want a quota error", err)
	}

	files.Limits = limits
	files.Limits.TenantBytes = 150
	if err := put("role", "five.md", []byte(strings.Repeat("z", 60))); !errors.Is(err, services.ErrFileQuota) {
		t.Errorf("over the tenant's byte quota: %v, want a quota error", err)
	}

	files.Limits = limits
	for path, content := range map[string]string{
		".env":           "PORT=1",
		"deploy/key.pem": "not even a key",
		"notes.md":       "slack token xoxb-" + "1234567890-1234567890-abcdefghijklmnopqrstuvwx",
		"aws.txt":        "AKIA" + "ABCDEFGHIJKLMNOP",
		"private.txt":    "-----BEGIN RSA PRIVATE KEY-----\nMIIB\n-----END RSA PRIVATE KEY-----",
	} {
		err := put("tenant", path, []byte(content))
		if !errors.Is(err, services.ErrFileSecret) || !strings.Contains(err.Error(), "vault") {
			t.Errorf("%s: %v, want a secret refusal pointing to the vault", path, err)
		}
	}
	if err := put("tenant", "about-keys.md", []byte("Keys live in the vault. Ask an admin for the sk- one.")); err != nil {
		t.Errorf("a file that only talks about keys was refused: %v", err)
	}
}
