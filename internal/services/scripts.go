package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scripts"
)

// ScriptService is the one door to library scripts (docs/agent-sandbox.md,
// section 5): saving drafts, approving a version, running one, and
// scheduling one. Every surface goes through it.
//
// Who may do what, by the script's scope. "agent" below is a named agent
// (users.is_agent); a scheduled job acts as the person who owns it.
// "Everyone" scripts are the tenant scope and the role everyone holds
// ("member"): both reach every person and agent in the business, so both
// are the admins' alone to change.
//
//	          everyone script   role script                    agent script
//	see, run  everyone          holders of the role, admins    that agent, admins
//	save      admins            holders (people), admins;      that agent, admins
//	                            agents holding the role
//	approve   admins            admins; a holder (person) who  admins
//	                            neither wrote the draft nor
//	                            asked for the approval, and
//	                            only if a person wrote it
//	retire    admins            admins, holders (people)       admins
//	schedule  people who may run it, confirmed on a card; never a named agent
//
// A named agent never approves, retires or schedules anything, and never
// saves an everyone script. What an agent wrote, only an admin approves:
// otherwise one person could ask for and approve code nobody else read.
//
// Saving only ever makes a draft. What runs is the approved version, and
// approving goes through one gated tool whose card Kit builds itself
// (scripts_approve.go). Built-in scripts are embedded in Kit: everyone
// may run them and nobody can change them.
//
// Devices and the website widget get nothing. Default deny: a scope not
// matched above is invisible, and a script the caller cannot see is
// reported as not found.
type ScriptService struct {
	pool  *pgxpool.Pool
	store *scripts.Store
	files *FileService

	// fetchers load a declared input by its source kind. Adding a data
	// source is adding an entry here; see scripts_inputs.go.
	fetchers map[string]inputFetcher
}

// NewScriptService returns the service on Postgres. It holds no state
// of its own, so any number of them behave as one: where scripts run is
// wired once for the process (SetScriptSandbox, SetScriptRunHost).
func NewScriptService(pool *pgxpool.Pool, files *FileService) *ScriptService {
	s := &ScriptService{pool: pool, store: scripts.NewStore(pool), files: files}
	s.fetchers = map[string]inputFetcher{scripts.SourceKeptFile: s.fetchKeptFile}
	return s
}

// scriptRuntime is where scripts run, for the whole process. The agent
// loop, the MCP server and the scheduler each hold their own Services;
// all of them must reach the same sandbox.
var scriptRuntime struct {
	mu      sync.RWMutex
	sandbox scripts.Sandbox
	host    ScriptRunHost
}

// SetScriptSandbox wires where scripts run outside an agent run: the
// tenant's own runners in production, the fake in tests. Until it is
// called nothing can run: a run fails as it does with no runner online.
func SetScriptSandbox(sb scripts.Sandbox) {
	scriptRuntime.mu.Lock()
	defer scriptRuntime.mu.Unlock()
	scriptRuntime.sandbox = sb
}

// ScriptRunHost runs fn in the sandbox of the agent run a tool call
// belongs to. inRun is false when the call is not inside a live agent
// run, and fn was not called. The agents app provides it.
type ScriptRunHost func(ctx context.Context, c *Caller, jobID *uuid.UUID, fn func(scripts.Session) error) (inRun bool, err error)

// SetScriptRunHost wires the agents app's sandbox-per-run in.
func SetScriptRunHost(h ScriptRunHost) {
	scriptRuntime.mu.Lock()
	defer scriptRuntime.mu.Unlock()
	scriptRuntime.host = h
}

// ScriptRef names a script: by id, or by name with an optional scope
// ("builtin", "tenant", "agent" for the calling agent's own, or a role
// name) when the name alone is ambiguous.
type ScriptRef struct {
	ID    string
	Name  string
	Scope string
}

// ErrScriptAmbiguous is returned when a name matches scripts in more
// than one scope the caller can see.
var ErrScriptAmbiguous = errors.New("more than one script has that name")

// scriptUsable reports whether the caller can hold scripts at all: a
// person, a named agent, or a job acting as its owner.
func scriptUsable(c *Caller) bool {
	return c != nil && c.TenantID != uuid.Nil && c.UserID != uuid.Nil && (c.IsUser() || c.Kind == CallerAgent)
}

// scriptPerson reports whether the caller is a person (or a job acting
// as one), not a named agent.
func scriptPerson(c *Caller) bool { return scriptUsable(c) && !c.AgentUser }

// scriptRead is the read rule; see the table on ScriptService.
func scriptRead(c *Caller, sc scripts.Scope) bool {
	if !scriptUsable(c) {
		return false
	}
	switch sc.Kind {
	case scripts.ScopeBuiltin:
		return true
	case scripts.ScopeTenant:
		return sc.ID == c.TenantID
	case scripts.ScopeRole:
		return (c.IsAdmin && !c.AgentUser) || slices.Contains(c.RoleIDs, sc.ID)
	case scripts.ScopeAgent:
		if c.AgentUser {
			return sc.ID == c.UserID
		}
		return c.IsAdmin
	}
	return false
}

// everyone reports whether a scope reaches every person and agent in the
// tenant: the tenant scope, or the role everyone holds.
func (s *ScriptService) everyone(ctx context.Context, tenantID uuid.UUID, sc scripts.Scope) (bool, error) {
	if sc.Kind != scripts.ScopeRole {
		return sc.Kind == scripts.ScopeTenant, nil
	}
	member, err := ResolveRoleID(ctx, s.pool, tenantID, models.RoleMember)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking up the everyone role: %w", err)
	}
	return sc.ID == member, nil
}

// personWrite is who among people may save to, or retire in, a scope.
// everyone is what ScriptService.everyone says of the scope.
func personWrite(c *Caller, sc scripts.Scope, everyone bool) bool {
	if !scriptPerson(c) || !scriptRead(c, sc) {
		return false
	}
	if everyone {
		return c.IsAdmin
	}
	switch sc.Kind {
	case scripts.ScopeRole:
		return c.IsAdmin || slices.Contains(c.RoleIDs, sc.ID)
	case scripts.ScopeAgent:
		return c.IsAdmin
	case scripts.ScopeTenant, scripts.ScopeBuiltin:
		return false
	}
	return false
}

// mayWrite is personWrite with the lookup it needs.
func (s *ScriptService) mayWrite(ctx context.Context, c *Caller, sc scripts.Scope) (bool, error) {
	if c == nil {
		return false, nil
	}
	everyone, err := s.everyone(ctx, c.TenantID, sc)
	if err != nil {
		return false, err
	}
	return personWrite(c, sc, everyone), nil
}

// canSave is the save rule: people by personWrite; a named agent to its
// own scope and to a role it holds, never to an everyone scope.
func (s *ScriptService) canSave(ctx context.Context, c *Caller, sc scripts.Scope) (bool, error) {
	if !scriptUsable(c) {
		return false, nil
	}
	everyone, err := s.everyone(ctx, c.TenantID, sc)
	if err != nil {
		return false, err
	}
	if !c.AgentUser {
		return personWrite(c, sc, everyone), nil
	}
	switch sc.Kind {
	case scripts.ScopeAgent:
		return sc.ID == c.UserID, nil
	case scripts.ScopeRole:
		return !everyone && slices.Contains(c.RoleIDs, sc.ID), nil
	case scripts.ScopeTenant, scripts.ScopeBuiltin:
		return false, nil
	}
	return false, nil
}

// review is what the approval rule needs to know about a draft.
type review struct {
	// everyone is ScriptService.everyone of the script's scope.
	everyone bool
	// author wrote the draft; nil when that user is gone.
	author *uuid.UUID
	// authorIsAgent is set when a named agent wrote it.
	authorIsAgent bool
	// requester asked for the approval card.
	requester *uuid.UUID
}

// canApprove is the approval rule. A person, never a named agent. An
// admin may approve anything they can see, their own draft included: a
// small business often has a single admin, and without the exception
// nothing that admin wrote could ever run; the card still puts the whole
// source and a sample run in front of them first. Anyone else approves
// only a role's script, in a role they hold that is not the everyone
// role, and only as a second person: not the one who wrote the draft,
// not the one who asked for the card, and never when an agent (or
// someone no longer here) wrote it, since then they would be the only
// person in the chain. The reason is empty when they may.
func canApprove(c *Caller, sc scripts.Scope, r review) (ok bool, reason string) {
	if !scriptPerson(c) || !scriptRead(c, sc) {
		return false, "you may not approve scripts in that scope"
	}
	if c.IsAdmin {
		return true, ""
	}
	switch {
	case sc.Kind != scripts.ScopeRole || r.everyone:
		return false, "only an admin can approve a script that everyone can run"
	case r.author == nil || r.authorIsAgent:
		return false, "an agent wrote this draft, so an admin has to approve it"
	case *r.author == c.UserID:
		return false, "you wrote this draft, so someone else has to approve it: an admin, or another member of the role"
	case r.requester != nil && *r.requester == c.UserID:
		return false, "you asked for this approval, so someone else has to give it: an admin, or another member of the role"
	}
	return true, ""
}

// filterFor is the scopes a caller's listing covers.
func filterFor(c *Caller) scripts.Filter {
	if c.AgentUser {
		return scripts.Filter{RoleIDs: c.RoleIDs, AgentIDs: []uuid.UUID{c.UserID}}
	}
	if c.IsAdmin {
		return scripts.Filter{AllRoles: true, AllAgents: true}
	}
	return scripts.Filter{RoleIDs: c.RoleIDs}
}

// target is a script a caller named: a row, or a built-in.
type target struct {
	Script  *scripts.Script
	Builtin *scripts.Builtin
}

func (t *target) name() string {
	if t.Builtin != nil {
		return t.Builtin.Name
	}
	return t.Script.Name
}

func (t *target) scope() scripts.Scope {
	if t.Builtin != nil {
		return scripts.Scope{Kind: scripts.ScopeBuiltin}
	}
	return t.Script.Scope
}

// resolve finds the script a ref names among those the caller can see.
// One it cannot see is ErrNotFound, exactly like one that does not exist.
func (s *ScriptService) resolve(ctx context.Context, c *Caller, ref ScriptRef) (*target, error) {
	if !scriptUsable(c) {
		return nil, ErrForbidden
	}
	if id := strings.TrimSpace(ref.ID); id != "" {
		scriptID, err := uuid.Parse(id)
		if err != nil {
			return nil, errors.New("script_id must be a UUID (see list_scripts)")
		}
		sc, err := s.store.Get(ctx, c.TenantID, scriptID)
		if errors.Is(err, scripts.ErrNotFound) || (err == nil && !scriptRead(c, sc.Scope)) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		return &target{Script: sc}, nil
	}
	name, err := scripts.CleanName(ref.Name)
	if err != nil {
		return nil, errors.New("give the script's name or script_id")
	}
	if hint := strings.TrimSpace(ref.Scope); hint != "" {
		return s.resolveIn(ctx, c, name, hint)
	}
	found, err := s.store.List(ctx, c.TenantID, withName(filterFor(c), name))
	if err != nil {
		return nil, err
	}
	var out []*target
	for i := range found {
		if scriptRead(c, found[i].Scope) {
			out = append(out, &target{Script: &found[i]})
		}
	}
	if b := scripts.GetBuiltin(name); b != nil {
		out = append(out, &target{Builtin: b})
	}
	switch len(out) {
	case 0:
		return nil, ErrNotFound
	case 1:
		return out[0], nil
	}
	return nil, fmt.Errorf("%w (%q): say which with scope, or use its script_id from list_scripts", ErrScriptAmbiguous, name)
}

func withName(f scripts.Filter, name string) scripts.Filter {
	f.Name = name
	return f
}

// resolveIn finds a script by name in the one scope a hint names.
func (s *ScriptService) resolveIn(ctx context.Context, c *Caller, name, hint string) (*target, error) {
	if hint == string(scripts.ScopeBuiltin) {
		if b := scripts.GetBuiltin(name); b != nil {
			return &target{Builtin: b}, nil
		}
		return nil, ErrNotFound
	}
	sc, err := s.scopeFor(ctx, c, hint)
	if err != nil {
		return nil, err
	}
	if !scriptRead(c, sc) {
		return nil, ErrNotFound
	}
	found, err := s.store.Find(ctx, c.TenantID, sc, name)
	if errors.Is(err, scripts.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &target{Script: found}, nil
}

// scopeFor turns a scope word into a scope: "tenant", "agent" (the
// calling agent's own) or a role name. It says nothing about access.
func (s *ScriptService) scopeFor(ctx context.Context, c *Caller, word string) (scripts.Scope, error) {
	switch word {
	case string(scripts.ScopeTenant):
		return scripts.Scope{Kind: scripts.ScopeTenant, ID: c.TenantID}, nil
	case string(scripts.ScopeAgent):
		if !c.AgentUser {
			return scripts.Scope{}, errors.New(`scope "agent" is an agent's own scripts; name one of those by its script_id (see list_scripts)`)
		}
		return scripts.Scope{Kind: scripts.ScopeAgent, ID: c.UserID}, nil
	}
	roleID, err := ResolveRoleID(ctx, s.pool, c.TenantID, word)
	if err != nil {
		return scripts.Scope{}, ErrNotFound
	}
	return scripts.Scope{Kind: scripts.ScopeRole, ID: roleID}, nil
}

// ScopeLabel says whose a script is, for a reader: "tenant", "role
// marketing", "agent Promo Writer", "built-in".
func (s *ScriptService) ScopeLabel(ctx context.Context, tenantID uuid.UUID, sc scripts.Scope) string {
	switch sc.Kind {
	case scripts.ScopeBuiltin:
		return "built-in"
	case scripts.ScopeTenant:
		return "tenant"
	case scripts.ScopeRole:
		names, err := s.files.RoleNames(ctx, tenantID, []uuid.UUID{sc.ID})
		if err == nil && names[sc.ID] != "" {
			return "role " + names[sc.ID]
		}
		return "role " + ShortID(sc.ID.String())
	case scripts.ScopeAgent:
		if u, err := models.GetUserByID(ctx, s.pool, tenantID, sc.ID); err == nil && u != nil && u.DisplayName != nil {
			return "agent " + scripts.OneLine(*u.DisplayName, 60)
		}
		return "agent " + ShortID(sc.ID.String())
	}
	return string(sc.Kind)
}

// approved returns the version of a script that runs: its approved one,
// checked against the pin. Anything else is an error saying why nothing
// runs. A draft is never returned, whatever its state.
func (s *ScriptService) approved(ctx context.Context, sc *scripts.Script) (*scripts.Version, error) {
	switch {
	case sc.Status == scripts.StatusRetired:
		return nil, fmt.Errorf("%w: script %q is retired", ErrScriptNotRunnable, sc.Name)
	case sc.Status != scripts.StatusApproved || sc.ApprovedVersionID == nil:
		return nil, fmt.Errorf("%w: script %q has no approved version yet. A draft does not run until a person approves it (approve_script)",
			ErrScriptNotRunnable, sc.Name)
	}
	v, err := s.store.Version(ctx, sc.TenantID, sc.ID, *sc.ApprovedVersionID)
	if err != nil {
		return nil, fmt.Errorf("%w: script %q: its approved version is missing", ErrScriptNotRunnable, sc.Name)
	}
	// The pin: this exact version was approved, and its bytes are still
	// the bytes that were approved.
	if v.ApprovedAt == nil || v.SHA256 != sc.ApprovedSHA256 || !v.Intact() {
		return nil, fmt.Errorf("%w: script %q does not match what was approved; save and approve it again", ErrScriptNotRunnable, sc.Name)
	}
	return v, nil
}

// ErrScriptNotRunnable is returned for a script with nothing approved to
// run: a draft, a retired script, or one that fails its pin.
var ErrScriptNotRunnable = errors.New("not runnable")
