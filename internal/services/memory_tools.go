package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

const (
	memoryScopeHelp = "Where the memory lives. 'user': yours alone (for an agent, the same as 'agent'). " +
		"'tenant': everyone in the workspace (people only; an agent can't write it). " +
		"A role name: everyone in that role, agents included. " +
		"'agent': a named agent's own memory, seen by that agent in every run (an agent uses it for itself; an admin names the agent in `agent`). " +
		"'agent_user': what one agent remembers about one person, used only in that agent's runs about that person " +
		"(an agent means its current run's subject; a person means themselves and names the agent in `agent`)."
	memoryAgentHelp = "The agent's name, when a person uses scope 'agent' or 'agent_user'. An agent leaves this out."
)

// MemoryTools defines the shared tool metadata for memory operations.
var MemoryTools = []ToolMeta{
	{Name: "save_memory", Effect: EffectInternal,
		Description: "Remember something for later. Store what Kit's own data doesn't hold: preferences, corrections, standing instructions, where to find things. " +
			"Never copy menu, event, task or other Kit data into memory; look that up when you need it. " +
			"Give each memory a short `name` and a one-line `description`: that pair is what gets listed later, and the body is read on demand. " +
			"Saving a `name` that already exists in the same scope overwrites it, so update a memory rather than adding a near-duplicate. " +
			"`kind` is 'fact' (default), 'feedback' (a standing instruction or correction about how to work: \"always\", \"never\", \"next time\") or 'reference' (where something lives). " +
			"Keep it short: the body holds at most 4 KB. " +
			"A standing instruction for the whole workspace (scope 'tenant', kind 'feedback') takes an admin; an agent can't put one in a role. " +
			"A save can't overwrite a named memory you couldn't edit. " +
			"To change or replace an existing memory in place, pass its `memory_id`: then only the fields you pass change, and `content` is optional.",
		Schema: props(map[string]any{
			"content":     field("string", "The memory itself, at most 4 KB. Required for a new memory. For feedback, state the instruction and, when known, why."),
			"scope":       field("string", memoryScopeHelp+" Default 'user'. Ignored with memory_id: a memory stays where it is."),
			"agent":       field("string", memoryAgentHelp),
			"kind":        map[string]any{"type": "string", "enum": []string{models.MemoryKindFact, models.MemoryKindFeedback, models.MemoryKindReference}, "description": "fact (default), feedback or reference."},
			"name":        field("string", "Short handle, unique within the scope, e.g. 'instagram-voice'. One line, at most 80 characters."),
			"description": field("string", "One line saying what this memory is for, so a reader can decide whether to open it. At most 200 characters."),
			"expires_at":  field("string", "Optional end date, YYYY-MM-DD (through the end of that day) or an RFC 3339 time. After it the memory is no longer returned. With memory_id, 'never' removes an end date."),
			"memory_id":   field("string", "Edit this existing memory in place instead of saving a new one. Only the fields you pass change."),
			"key":         field("string", "Optional dedup key for a cursor or watermark: re-saving the same key and scope overwrites in place. Read it back with get_memory. Use `name` instead for anything a reader should find in a list."),
		})},
	{Name: "search_memories", Effect: EffectRead,
		Description: "Search or list saved memories you can see. With `query`, full-text search over names, descriptions and bodies. Without it, list them (newest first), " +
			"optionally narrowed by `scope` and `kind`: kind 'feedback' lists standing instructions, scope 'agent_user' lists what agents remember about you. " +
			"Results show each memory's id, scope, kind and the start of its body; read a whole one with get_memory.",
		Schema: props(map[string]any{
			"query": field("string", "Search words. Leave out to list."),
			"scope": field("string", "Only this scope: 'user', 'tenant', a role name, 'agent' or 'agent_user'. Leave out for everything you can see."),
			"agent": field("string", memoryAgentHelp),
			"kind":  field("string", "Only this kind: fact, feedback or reference."),
		})},
	{Name: "get_memory", Effect: EffectRead,
		Description: "Read a memory's full body. Pass its `name` (as listed), its `memory_id`, or the dedup `key` it was saved under. " +
			"A name that exists in more than one scope you can see returns each of them, labelled.",
		Schema: props(map[string]any{
			"name":      field("string", "The memory's name, exactly as listed."),
			"memory_id": field("string", "The memory UUID."),
			"key":       field("string", "The exact dedup key the memory was saved under."),
			"scope":     field("string", "Optional: only look in this scope ('user', 'tenant', a role name, 'agent' or 'agent_user')."),
			"agent":     field("string", memoryAgentHelp),
		})},
	{Name: "forget_memory", Effect: EffectInternal,
		Description: "Delete a memory by id. You can forget your own memories, what agents remember about you, and shared memories you wrote; admins can forget any shared one. " +
			"An agent can forget its own memory, its memory about the current run's subject, and what it wrote itself in a role.",
		Schema: propsReq(map[string]any{"memory_id": field("string", "The memory UUID")}, "memory_id")},
}

// MemoryToolArgs is the input of every memory tool, parsed the same way on
// both surfaces.
type MemoryToolArgs struct {
	Content     string `json:"content"`
	Scope       string `json:"scope"`
	Agent       string `json:"agent"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Description string `json:"description"`
	ExpiresAt   string `json:"expires_at"`
	MemoryID    string `json:"memory_id"`
	Key         string `json:"key"`
	Query       string `json:"query"`
}

// IsMemoryToolRefusal reports whether err is one a memory tool reports as
// its result (a refusal or a miss the caller can act on) rather than a
// failure of Kit's.
func IsMemoryToolRefusal(err error) bool {
	var bad *MemoryInputError
	if errors.As(err, &bad) {
		return true
	}
	for _, known := range []error{ErrAgentTenantMemory, ErrMemoryNoSubject, ErrMemoryOtherAgent, ErrMemoryAgentAdmin,
		ErrMemoryNeedsAgent, ErrMemoryNoUser, ErrSubjectRunMemory, ErrMemoryGone, ErrMemoryFull, ErrForbidden, ErrNotFound, models.ErrMemoryNameTaken,
		models.ErrMemoryNameHeld, ErrAgentMemberMemory, ErrAgentRoleFeedback, ErrSubjectRunFeedback, ErrTenantFeedbackAdmin, ErrMemoryFeedbackEdit} {
		if errors.Is(err, known) {
			return true
		}
	}
	return false
}

// RunMemoryTool executes one memory tool for a caller and returns its
// text. The agent-loop and MCP handlers are both thin wrappers over it, so
// the two surfaces accept the same inputs and say the same things.
// sessionID is the enclosing chat or run session, uuid.Nil over MCP.
func (s *MemoryService) RunMemoryTool(ctx context.Context, c *Caller, name string, args MemoryToolArgs, sessionID uuid.UUID) (string, error) {
	switch name {
	case "save_memory":
		res, err := s.SaveMemory(ctx, c, MemorySave{
			Content: args.Content, Scope: args.Scope, Agent: args.Agent, Key: args.Key, Kind: args.Kind,
			Name: args.Name, Description: args.Description, ExpiresAt: args.ExpiresAt,
			MemoryID: args.MemoryID, SessionID: sessionID,
		})
		if err != nil {
			return "", err
		}
		return FormatMemorySaved(res), nil
	case "search_memories":
		found, err := s.Search(ctx, c, MemoryQuery{Query: args.Query, Scope: args.Scope, Agent: args.Agent, Kind: args.Kind})
		if err != nil {
			return "", err
		}
		return FormatMemoryList(found), nil
	case "get_memory":
		found, err := s.Get(ctx, c, MemoryGet{MemoryID: args.MemoryID, Name: args.Name, Key: args.Key, Scope: args.Scope, Agent: args.Agent})
		if errors.Is(err, ErrMemoryGone) && args.Key != "" && args.MemoryID == "" && args.Name == "" {
			// A cursor that was never written is an answer, not an error.
			return fmt.Sprintf("No memory stored under key %q.", args.Key), nil
		}
		if err != nil {
			return "", err
		}
		return FormatMemoryBodies(found), nil
	case "forget_memory":
		id, err := uuid.Parse(strings.TrimSpace(args.MemoryID))
		if err != nil {
			return "Invalid memory ID.", nil
		}
		if err := s.Forget(ctx, c, id); err != nil {
			return "", err
		}
		return "Memory forgotten.", nil
	}
	return "", fmt.Errorf("unknown memory tool: %s", name)
}

// ParseMemoryToolArgs reads a tool call's JSON input.
func ParseMemoryToolArgs(input json.RawMessage) (MemoryToolArgs, error) {
	var args MemoryToolArgs
	if len(input) == 0 {
		return args, nil
	}
	if err := json.Unmarshal(input, &args); err != nil {
		return args, fmt.Errorf("parsing input: %w", err)
	}
	return args, nil
}

// FormatMemorySaved is save_memory's result text.
func FormatMemorySaved(res *MemorySaved) string {
	var b strings.Builder
	if res.Updated {
		fmt.Fprintf(&b, "Updated the existing memory [%s].", res.ID)
	} else {
		fmt.Fprintf(&b, "Got it, I'll remember that. [%s]", res.ID)
	}
	if len(res.Related) > 0 {
		b.WriteString("\n\nOther standing instructions already in this scope. If the new one contradicts any of them, " +
			"ask whether to replace it; to replace, forget the old one (forget_memory) or rewrite it (save_memory with its memory_id):\n")
		b.WriteString(formatMemoryLines(res.Related))
	}
	return b.String()
}

// FormatMemoryList is search_memories' result text.
func FormatMemoryList(found []models.Memory) string {
	if len(found) == 0 {
		return "No relevant memories found."
	}
	return "Memories:\n" + formatMemoryLines(found)
}

// memorySnippetMax is how much of a body a list shows.
const memorySnippetMax = 300

func formatMemoryLines(found []models.Memory) string {
	var b strings.Builder
	for i := range found {
		m := &found[i]
		fmt.Fprintf(&b, "- [%s] (%s) ", m.ID, memoryTags(m))
		if m.Name != "" {
			b.WriteString(m.Name)
			if m.Description != "" {
				b.WriteString(" — " + m.Description)
			}
			b.WriteString(": ")
		}
		b.WriteString(memorySnippet(m.Content, memorySnippetMax))
		b.WriteByte('\n')
	}
	return b.String()
}

// FormatMemoryBodies is get_memory's result text: each memory in full.
func FormatMemoryBodies(found []models.Memory) string {
	parts := make([]string, 0, len(found))
	for i := range found {
		m := &found[i]
		head := fmt.Sprintf("[%s] (%s)", m.ID, memoryTags(m))
		if m.Name != "" {
			head += " " + m.Name
		}
		if m.Description != "" {
			head += " — " + m.Description
		}
		parts = append(parts, head+"\n"+m.Content)
	}
	return strings.Join(parts, "\n\n")
}

// memoryTags is the bracketed facts about a memory: scope, kind, expiry.
func memoryTags(m *models.Memory) string {
	tags := m.ScopeLabel() + "; " + m.Kind
	if by := m.NotedByAgent(); by != "" {
		tags += "; noted by agent " + by
	}
	if m.ExpiresAt != nil {
		tags += "; expires " + m.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	return tags
}

// memorySnippet is the start of s on one line, cut at limit bytes.
func memorySnippet(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !strings.HasPrefix(s[cut:], " ") && cut > limit-20 {
		cut--
	}
	return strings.ToValidUTF8(s[:cut], "") + "…"
}
