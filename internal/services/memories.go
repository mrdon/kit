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
//	tenant         read; save facts and references;           read only
//	               edit/forget what they wrote; standing
//	               instructions (feedback) and anything
//	               else: admins
//	<role name>    read and save in roles they hold           read in roles it holds; save facts and
//	               (admins: any), feedback included;          references there, never feedback, never
//	               edit/forget what they wrote; anything      in the implicit `member` role; edit/forget
//	               else: admins                               only what it wrote itself
//	user           their own: everything                      (means its own agent scope)
//	agent          admins only, naming the agent              its own: everything
//	agent_user     about themselves: everything, naming the   about the run's subject only:
//	               agent to save. Nobody else's.              everything. No subject, no access.
//
// Saving under a name (or key) that exists in the scope overwrites it only
// if the caller could have edited that memory by id. The SQL in
// models/memory_access.go enforces the read and edit/forget columns;
// resolveScope and checkFeedback enforce what a save may target.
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
	// ErrAgentMemberMemory: every user holds `member`, so a memory there
	// is as good as tenant-wide.
	// ErrSubjectRunMemory: a run about one person reads that person's
	// material, so what it saves stays with that person. Anything wider
	// would carry one person's mail into runs about everybody else.
	ErrSubjectRunMemory = errors.New("this run is about one person, so it can only save to scope 'agent_user' (what you remember about them); " +
		"nothing from this run may go into your general memory or a role's")
	// ErrSubjectRunFeedback: a run about a person reads that person's mail,
	// and what it saves is read again in later runs about them. An
	// instruction saved there could be one the mail planted. Instructions
	// are the person's, written in chat or the console.
	ErrSubjectRunFeedback = errors.New("a run about one person can't save a standing instruction (kind feedback): those come from the person. " +
		"Save it as a plain fact, and say in your summary if the person should decide")
	ErrAgentMemberMemory = errors.New("an agent can't save to the `member` role, which is everyone; use scope 'agent' or a role for your team")
	// ErrAgentRoleFeedback: a role's standing instructions are read by its
	// people and its other agents as orders. Those come from people.
	ErrAgentRoleFeedback = errors.New("an agent can't save a standing instruction (kind feedback) to a role; save it to scope 'agent' for yourself, " +
		"or as a fact for the role and say in your summary that a person should decide")
	// ErrTenantFeedbackAdmin: a workspace-wide standing instruction steers
	// every chat and every agent.
	ErrTenantFeedbackAdmin = errors.New("only an admin can set or change a standing instruction for the whole workspace; " +
		"save it for a role you are in or for yourself, or ask an admin")
	ErrMemoryFeedbackEdit = errors.New("no memory you can change matches that, or it lives where you can't set a standing instruction " +
		"(an agent can't in a role; only an admin can for the whole workspace)")
	ErrMemoryFull = fmt.Errorf("that scope already holds %d memories, the most it can. Merge related memories into one "+
		"(save_memory with memory_id rewrites one in place) or forget ones that no longer matter (forget_memory), then save again", MemoryScopeCap)
)

// MemoryInputError is a tool call the caller can fix: a bad kind, a past
// end date. Like the refusals above, its text is the tool result.
type MemoryInputError struct{ msg string }

func (e *MemoryInputError) Error() string { return e.msg }

func badMemoryInput(format string, args ...any) error {
	return &MemoryInputError{msg: fmt.Sprintf(format, args...)}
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
		return nil, badMemoryInput("content is required when saving a new memory")
	}
	if in.Scope == "" {
		in.Scope = string(models.ScopeTypeUser)
		if c.AgentUser && c.SubjectUserID != nil {
			// The one scope a run about a person may save to.
			in.Scope = models.MemoryClassAgentUser
		}
	}
	target, err := s.resolveScope(ctx, c, in.Scope, in.Agent, true)
	if err != nil {
		return nil, err
	}
	if err := checkFeedback(c, in.Kind, target); err != nil {
		return nil, err
	}
	if in.Key != "" && in.Name != "" {
		return nil, badMemoryInput("pass `name` or `key`, not both: either one makes the memory a single value that the next save overwrites")
	}
	if in.Key != "" && target.subjectID != nil {
		return nil, badMemoryInput("an agent_user memory can't use `key`; give it a `name` instead, which overwrites the same way")
	}
	w := models.MemoryWrite{
		TenantID: c.TenantID, Writer: memoryViewer(c), RoleID: target.roleID, ScopeUserID: target.scopeUserID,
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
	if errors.Is(err, models.ErrMemoryNameHeld) {
		return nil, models.ErrMemoryNameHeld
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
		if in.Kind == models.MemoryKindFeedback && (c.AgentUser || !c.IsAdmin) {
			return nil, ErrMemoryFeedbackEdit
		}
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
	// MemoryContentMax bounds one memory's body, in bytes. Memories are
	// written into prompts; a memory is a note, not a document.
	MemoryContentMax = 4096
)

// checkFeedback refuses a standing instruction where this caller may not
// create one: an agent in a role, a non-admin for the whole workspace.
func checkFeedback(c *Caller, kind string, target memoryScope) error {
	if kind != models.MemoryKindFeedback {
		return nil
	}
	switch {
	case c.AgentUser && c.SubjectUserID != nil:
		return ErrSubjectRunFeedback
	case c.AgentUser && target.class == models.MemoryClassRole:
		return ErrAgentRoleFeedback
	case !c.AgentUser && !c.IsAdmin && target.class == models.MemoryClassTenant:
		return ErrTenantFeedbackAdmin
	}
	return nil
}

func validateMemoryFields(c *Caller, in *MemorySave) (memoryFields, error) {
	var out memoryFields
	in.Kind = strings.ToLower(strings.TrimSpace(in.Kind))
	in.Name, in.Description, in.Key = strings.TrimSpace(in.Name), strings.TrimSpace(in.Description), strings.TrimSpace(in.Key)
	if err := validMemoryKind(in.Kind); err != nil {
		return out, err
	}
	if len(in.Content) > MemoryContentMax {
		return out, badMemoryInput("content is %d bytes; a memory holds at most %d. Keep the point and drop the rest, or split it into separate named memories",
			len(in.Content), MemoryContentMax)
	}
	for _, text := range []string{in.Content, in.Name, in.Description, in.Key} {
		if strings.ContainsRune(text, 0) {
			return out, badMemoryInput("memory text can't contain NUL characters")
		}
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
		if publicMemoryReader(c) {
			// Listing a scope is for the people who work here.
			return nil, badMemoryInput("pass a `query`: search_memories needs something to search for here")
		}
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
