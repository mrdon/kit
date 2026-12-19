package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
)

// MemoryScopeCap is the most live memories one scope may hold when an
// agent writes to it, or when it is an agent's memory. It is also how many
// lines of one scope an agent run's prompt index shows.
const MemoryScopeCap = 200

// MemoryService handles memory operations with authorization. Both tool
// surfaces go through RunMemoryTool, so who may address which scope is
// decided here and nowhere else:
//
//	scope          a person (Slack, console chat, MCP)        a named agent, in a run
//	tenant         read; save; edit/forget: admins            read only
//	<role name>    read and save in roles they hold           read, save, edit, forget in
//	               (admins: any); edit/forget: admins         roles it holds
//	user           their own: everything                      (means its own agent scope)
//	agent          admins only, naming the agent              its own: everything
//	agent_user     about themselves: everything, naming the   about the run's subject only:
//	               agent to save. Nobody else's.              everything. No subject, no access.
//
// The SQL in models/memory_access.go enforces the read and edit/forget
// columns; resolveScope enforces what a save may target.
type MemoryService struct {
	pool *pgxpool.Pool
}

// Errors a memory tool reports to whoever called it. Their text is the
// tool result, so it is written for the model (or person) reading it.
var (
	// ErrAgentTenantMemory is returned when a named agent tries to save a
	// tenant-wide memory.
	ErrAgentTenantMemory = errors.New("an agent can't save a tenant-wide memory; use scope 'agent' or one of your roles")
	ErrMemoryNoSubject   = errors.New("this run has no subject user, so there is no agent_user memory to use; use scope 'agent' or one of your roles")
	ErrMemoryOtherAgent  = errors.New("leave `agent` out: in a run you can only use your own memory")
	ErrMemoryAgentAdmin  = errors.New("only an admin can read or change an agent's own memory; a role scope reaches the agents in that role")
	ErrMemoryNeedsAgent  = errors.New("name the agent in `agent`")
	ErrMemoryNoUser      = errors.New("there is no signed-in person here to hold a personal memory")
	ErrMemoryGone        = errors.New("no memory matches that among the ones you can use")
	ErrMemoryFull        = fmt.Errorf("that scope already holds %d memories, the most it can. Merge related memories into one "+
		"(save_memory with memory_id rewrites one in place) or forget ones that no longer matter (forget_memory), then save again", MemoryScopeCap)
)

// MemoryInputError is a tool call the caller can fix: a bad kind, a past
// end date. Like the refusals above, its text is the tool result.
type MemoryInputError struct{ msg string }

func (e *MemoryInputError) Error() string { return e.msg }

func badMemoryInput(format string, args ...any) error {
	return &MemoryInputError{msg: fmt.Sprintf(format, args...)}
}

// memoryScope is a resolved scope: enough to filter a read or target a
// save.
type memoryScope struct {
	class       string
	roleID      *uuid.UUID
	scopeUserID *uuid.UUID
	agentID     *uuid.UUID
	subjectID   *uuid.UUID
}

// filter narrows a read to this scope. The agent id only matters for a
// person, who named the agent; the SQL ignores it for an agent caller.
func (m memoryScope) filter() models.MemoryFilter {
	return models.MemoryFilter{Class: m.class, RoleID: m.roleID, AgentID: m.agentID}
}

// memoryViewer says who is asking, for the SQL boundary.
func memoryViewer(c *Caller) models.MemoryViewer {
	v := models.MemoryViewer{
		TenantID: c.TenantID,
		UserID:   c.UserID,
		RoleIDs:  c.RoleIDs,
		Agent:    c.AgentUser,
		Admin:    c.IsAdmin && !c.AgentUser,
	}
	if c.AgentUser {
		v.SubjectID = c.SubjectUserID
	}
	return v
}

// resolveScope turns the scope and agent a tool call named into a
// memoryScope, refusing what this caller may not address. forWrite also
// applies the rules that only bind a save.
func (s *MemoryService) resolveScope(ctx context.Context, c *Caller, scope, agentName string, forWrite bool) (memoryScope, error) {
	scope, agentName = strings.TrimSpace(scope), strings.TrimSpace(agentName)
	if c.AgentUser && agentName != "" {
		return memoryScope{}, ErrMemoryOtherAgent
	}
	switch scope {
	case string(models.ScopeTypeUser):
		if c.AgentUser {
			return s.agentScope(ctx, c, "", models.MemoryClassAgent)
		}
		if c.UserID == uuid.Nil {
			return memoryScope{}, ErrMemoryNoUser
		}
		return memoryScope{class: models.MemoryClassUser, scopeUserID: &c.UserID}, nil
	case string(models.ScopeTypeTenant):
		// Tenant memory is read into everyone's context, so one agent
		// could steer every other agent and assistant with it.
		if forWrite && c.AgentUser {
			return memoryScope{}, ErrAgentTenantMemory
		}
		return memoryScope{class: models.MemoryClassTenant}, nil
	case models.MemoryClassAgent, models.MemoryClassAgentUser:
		if !forWrite && !c.AgentUser && scope == models.MemoryClassAgentUser && agentName == "" {
			// "What do agents remember about me?", across all of them.
			if c.UserID == uuid.Nil {
				return memoryScope{}, ErrMemoryNoUser
			}
			return memoryScope{class: scope, subjectID: &c.UserID}, nil
		}
		return s.agentScope(ctx, c, agentName, scope)
	}
	if forWrite && !c.IsAdmin && !hasRole(c, scope) {
		return memoryScope{}, ErrForbidden
	}
	rid, err := ResolveRoleID(ctx, s.pool, c.TenantID, scope)
	if err != nil {
		return memoryScope{}, err
	}
	return memoryScope{class: models.MemoryClassRole, roleID: &rid}, nil
}

// agentScope resolves the two agent-held scopes. An agent addresses its
// own (and its run's subject); a person names the agent, and is either an
// admin working on the agent's own memory or anyone working on what the
// agent holds about themselves.
func (s *MemoryService) agentScope(ctx context.Context, c *Caller, agentName, class string) (memoryScope, error) {
	if c.UserID == uuid.Nil {
		return memoryScope{}, ErrMemoryNoUser
	}
	out := memoryScope{class: class}
	if c.AgentUser {
		out.scopeUserID, out.agentID = &c.UserID, &c.UserID
		if class == models.MemoryClassAgentUser {
			if c.SubjectUserID == nil {
				return memoryScope{}, ErrMemoryNoSubject
			}
			out.subjectID = c.SubjectUserID
		}
		return out, nil
	}
	if class == models.MemoryClassAgent && !c.IsAdmin {
		return memoryScope{}, ErrMemoryAgentAdmin
	}
	if agentName == "" {
		return memoryScope{}, ErrMemoryNeedsAgent
	}
	agentID, err := models.FindAgentUserID(ctx, s.pool, c.TenantID, agentName)
	if err != nil {
		return memoryScope{}, err
	}
	if agentID == uuid.Nil {
		return memoryScope{}, fmt.Errorf("no agent named %q: %w", agentName, ErrNotFound)
	}
	out.scopeUserID, out.agentID = &agentID, &agentID
	if class == models.MemoryClassAgentUser {
		out.subjectID = &c.UserID
	}
	return out, nil
}

// MemorySave is one save_memory call.
type MemorySave struct {
	Content     string
	Scope       string // empty means 'user'
	Agent       string
	Key         string
	Kind        string
	Name        string
	Description string
	ExpiresAt   string
	// MemoryID edits that memory in place instead of saving a new one.
	MemoryID  string
	SessionID uuid.UUID
}

// MemorySaved is what a save did.
type MemorySaved struct {
	ID      uuid.UUID
	Updated bool
	// Related lists the other standing instructions already in the scope a
	// feedback memory was saved to, so a clash is seen even if nobody
	// searched first.
	Related []models.Memory
}

// SaveMemory saves a memory, overwrites the one with the same name or key
// in the same scope, or (with MemoryID) edits an existing one in place.
func (s *MemoryService) SaveMemory(ctx context.Context, c *Caller, in MemorySave) (*MemorySaved, error) {
	fields, err := validateMemoryFields(c, &in)
	if err != nil {
		return nil, err
	}
	if in.MemoryID != "" {
		return s.edit(ctx, c, in, fields)
	}
	if strings.TrimSpace(in.Content) == "" {
		return nil, badMemoryInput("content is required")
	}
	if in.Scope == "" {
		in.Scope = string(models.ScopeTypeUser)
	}
	target, err := s.resolveScope(ctx, c, in.Scope, in.Agent, true)
	if err != nil {
		return nil, err
	}
	if in.Key != "" && in.Name != "" {
		return nil, badMemoryInput("pass `name` or `key`, not both: either one makes the memory a single value that the next save overwrites")
	}
	if in.Key != "" && target.subjectID != nil {
		return nil, badMemoryInput("an agent_user memory can't use `key`; give it a `name` instead, which overwrites the same way")
	}
	w := models.MemoryWrite{
		TenantID: c.TenantID, RoleID: target.roleID, ScopeUserID: target.scopeUserID,
		AgentUserID: target.agentID, SubjectUserID: target.subjectID,
		Content: in.Content, Kind: in.Kind, Name: in.Name, Key: in.Key, Description: in.Description,
		ExpiresAt: fields.expiresAt, SessionID: in.SessionID,
	}
	if c.AgentUser || target.agentID != nil {
		w.Cap = MemoryScopeCap
	}
	id, updated, err := models.SaveMemory(ctx, s.pool, w)
	if errors.Is(err, models.ErrMemoryScopeFull) {
		return nil, ErrMemoryFull
	}
	if err != nil {
		return nil, err
	}
	out := &MemorySaved{ID: id, Updated: updated}
	if in.Kind == models.MemoryKindFeedback {
		out.Related = s.otherFeedback(ctx, c, target, id)
	}
	return out, nil
}

func (s *MemoryService) edit(ctx context.Context, c *Caller, in MemorySave, fields memoryFields) (*MemorySaved, error) {
	id, err := uuid.Parse(strings.TrimSpace(in.MemoryID))
	if err != nil {
		return nil, ErrMemoryGone
	}
	e := models.MemoryEdit{
		Content: optionalText(in.Content), Kind: optionalText(in.Kind),
		Name: optionalText(in.Name), Description: optionalText(in.Description),
		SetExpiry: fields.setExpiry, ExpiresAt: fields.expiresAt,
	}
	err = models.EditMemory(ctx, s.pool, memoryViewer(c), id, e)
	if errors.Is(err, models.ErrMemoryNotFound) {
		return nil, ErrMemoryGone
	}
	if err != nil {
		return nil, err
	}
	return &MemorySaved{ID: id, Updated: true}, nil
}

// otherFeedback lists the live standing instructions that share a scope
// with the one just saved. Best effort: a failure here must not turn a
// save that happened into an error.
func (s *MemoryService) otherFeedback(ctx context.Context, c *Caller, target memoryScope, savedID uuid.UUID) []models.Memory {
	f := target.filter()
	f.Kind = models.MemoryKindFeedback
	found, err := models.ListMemories(ctx, s.pool, memoryViewer(c), f, "", 21)
	if err != nil {
		return nil
	}
	out := found[:0]
	for _, m := range found {
		if m.ID != savedID {
			out = append(out, m)
		}
	}
	return out
}

// optionalText is nil for a field the caller left out.
func optionalText(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}

// memoryFields are the parsed forms of a save's free-text fields.
type memoryFields struct {
	expiresAt *time.Time
	setExpiry bool
}

const (
	memoryNameMax        = 80
	memoryDescriptionMax = 200
)

func validateMemoryFields(c *Caller, in *MemorySave) (memoryFields, error) {
	var out memoryFields
	in.Kind = strings.ToLower(strings.TrimSpace(in.Kind))
	in.Name, in.Description, in.Key = strings.TrimSpace(in.Name), strings.TrimSpace(in.Description), strings.TrimSpace(in.Key)
	if err := validMemoryKind(in.Kind); err != nil {
		return out, err
	}
	if len(in.Name) > memoryNameMax || strings.ContainsAny(in.Name, "\r\n") {
		return out, badMemoryInput("name must be one line of at most %d characters", memoryNameMax)
	}
	if len(in.Description) > memoryDescriptionMax || strings.ContainsAny(in.Description, "\r\n") {
		return out, badMemoryInput("description must be one line of at most %d characters", memoryDescriptionMax)
	}
	raw := strings.TrimSpace(in.ExpiresAt)
	switch strings.ToLower(raw) {
	case "":
		return out, nil
	case "never", "none":
		out.setExpiry = true
		return out, nil
	}
	at, err := parseMemoryExpiry(raw, c.Location())
	if err != nil {
		return out, err
	}
	if !at.After(time.Now()) {
		return out, badMemoryInput("expires_at is in the past; give a future date, or leave it out for a memory that doesn't expire")
	}
	out.expiresAt, out.setExpiry = &at, true
	return out, nil
}

func validMemoryKind(kind string) error {
	switch kind {
	case "", models.MemoryKindFact, models.MemoryKindFeedback, models.MemoryKindReference:
		return nil
	}
	return badMemoryInput("kind must be one of fact, feedback or reference, not %q", kind)
}

// parseMemoryExpiry reads an end date. A bare date means through the last
// second of that day where the caller is.
func parseMemoryExpiry(raw string, loc *time.Location) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04", raw, loc); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", raw, loc); err == nil {
		return t.AddDate(0, 0, 1).Add(-time.Second), nil
	}
	return time.Time{}, badMemoryInput("expires_at %q is not a date; use YYYY-MM-DD or an RFC 3339 time", raw)
}

// Save is the short form of SaveMemory for callers that only have a fact
// and a scope.
func (s *MemoryService) Save(ctx context.Context, c *Caller, content, scope, key string, sessionID uuid.UUID) error {
	_, err := s.SaveMemory(ctx, c, MemorySave{Content: content, Scope: scope, Key: key, SessionID: sessionID})
	return err
}

// MemoryQuery is one search_memories call. Every field is optional: with
// no query it lists.
type MemoryQuery struct {
	Query string
	Scope string
	Agent string
	Kind  string
}

const (
	memorySearchLimit = 20
	memoryListLimit   = 100
)

// Search finds memories the caller may read, optionally narrowed to one
// scope and kind. Without a query it lists them, newest first.
func (s *MemoryService) Search(ctx context.Context, c *Caller, q MemoryQuery) ([]models.Memory, error) {
	f, err := s.readFilter(ctx, c, q.Scope, q.Agent)
	if err != nil {
		return nil, err
	}
	f.Kind = strings.ToLower(strings.TrimSpace(q.Kind))
	if err := validMemoryKind(f.Kind); err != nil {
		return nil, err
	}
	limit := memorySearchLimit
	if strings.TrimSpace(q.Query) == "" {
		limit = memoryListLimit
	}
	return models.ListMemories(ctx, s.pool, memoryViewer(c), f, strings.TrimSpace(q.Query), limit)
}

// MemoryGet is one get_memory call: a memory id, a name or a dedup key,
// optionally narrowed to a scope.
type MemoryGet struct {
	MemoryID string
	Name     string
	Key      string
	Scope    string
	Agent    string
}

// Get reads memory bodies and marks them read. A name can exist in more
// than one scope the caller sees; all of them come back.
func (s *MemoryService) Get(ctx context.Context, c *Caller, in MemoryGet) ([]models.Memory, error) {
	f, err := s.readFilter(ctx, c, in.Scope, in.Agent)
	if err != nil {
		return nil, err
	}
	ref := models.MemoryRef{Name: strings.TrimSpace(in.Name), Key: strings.TrimSpace(in.Key)}
	if raw := strings.TrimSpace(in.MemoryID); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, ErrMemoryGone
		}
		ref.ID = &id
		// An admin who listed an agent's memory can open one by its id.
		f.AdminAgentScopes = f.Class == ""
	}
	if ref.ID == nil && ref.Name == "" && ref.Key == "" {
		return nil, badMemoryInput("pass one of memory_id, name or key")
	}
	found, err := models.ReadMemories(ctx, s.pool, memoryViewer(c), f, ref)
	if errors.Is(err, models.ErrMemoryNotFound) {
		return nil, ErrMemoryGone
	}
	return found, err
}

func (s *MemoryService) readFilter(ctx context.Context, c *Caller, scope, agentName string) (models.MemoryFilter, error) {
	if strings.TrimSpace(scope) == "" {
		if strings.TrimSpace(agentName) != "" {
			return models.MemoryFilter{}, badMemoryInput("`agent` needs a scope with it: 'agent' or 'agent_user'")
		}
		return models.MemoryFilter{}, nil
	}
	target, err := s.resolveScope(ctx, c, scope, agentName, false)
	if err != nil {
		return models.MemoryFilter{}, err
	}
	return target.filter(), nil
}

// Forget deletes a memory the caller may change: for a person their own
// and what agents hold about them (admins also anything not about one
// particular person), for an agent what it could have written.
func (s *MemoryService) Forget(ctx context.Context, c *Caller, memoryID uuid.UUID) error {
	err := models.ForgetMemory(ctx, s.pool, memoryViewer(c), memoryID)
	if errors.Is(err, models.ErrMemoryNotFound) {
		return ErrMemoryGone
	}
	return err
}
