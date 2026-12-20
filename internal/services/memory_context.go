package services

import (
	"context"
	"embed"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/prompts"
)

//go:embed prompts/*.tmpl
var promptFS embed.FS

var promptSet = prompts.MustParse(promptFS, "prompts/*.tmpl")

const (
	// contextInstructionLimit bounds the standing instructions written
	// into a person's chat prompt in full.
	contextInstructionLimit = 30
	// contextFactLimit is how many remembered facts a person's chat gets,
	// picked by relevance to what they just said.
	contextFactLimit = 8
	// contextInstructionMax and contextFactMax bound one line of each,
	// in bytes. Bodies are capped at save (MemoryContentMax); these keep
	// older or larger rows from swelling every prompt.
	contextInstructionMax = 1000
	contextFactMax        = 600
	// contextFactLimitPublic is contextFactLimit for the website widget
	// and paired devices: what their prompts carried before memories had
	// kinds, and no more.
	contextFactLimitPublic = 5
)

// publicMemoryReader reports whether c is the anonymous website widget
// or a shared device. Neither is a person anyone gave an instruction to:
// standing instructions are written for staff, and "list everything" is
// not a question a visitor gets to ask. They keep what they always had:
// a few remembered facts in the prompt, and search by query.
func publicMemoryReader(c *Caller) bool {
	return c.Kind == CallerWidget || c.Kind == CallerDevice
}

// memoryContext is the memory part of a system prompt that does not
// depend on the message being answered, or "" when there is nothing to
// say. It only changes when memories do, so it can sit in the cached part
// of the prompt.
//
// Standing instructions are written out in full for whoever must follow
// them, since an instruction only works if it is always in view: a
// person's chat gets theirs, and a named agent's run gets the ones people
// wrote where it reads. An agent then gets an index (name and description
// of everything its run may read) and opens bodies with get_memory. The
// facts relevant to one message are relevantFacts.
func memoryContext(ctx context.Context, pool *pgxpool.Pool, c *Caller) string {
	if publicMemoryReader(c) {
		return ""
	}
	if c.AgentUser {
		return strings.TrimSpace(standingInstructions(ctx, pool, c) + "\n\n" + memoryIndex(ctx, pool, c))
	}
	return standingInstructions(ctx, pool, c)
}

// standingInstructions is the feedback memories c must follow, in full,
// newest first and bounded in count and in the length of each; "" when
// there are none.
//
// An instruction comes from a person, so nothing a named agent wrote is
// ever listed: not what an agent left in a role or tenant-wide (a note,
// not an order), and not an agent's own notes to itself, which stay in
// its index. A person gets theirs, their roles' and the workspace's, and
// not what agents hold about them, which is for those agents. An agent's
// run gets what people wrote for the workspace, its roles, the agent
// itself, and the agent about the person the run is for.
func standingInstructions(ctx context.Context, pool *pgxpool.Pool, c *Caller) string {
	filter := models.MemoryFilter{Kind: models.MemoryKindFeedback, ExcludeAgentAuthored: true}
	tmpl := "system_memory_agent_instructions.tmpl"
	if !c.AgentUser {
		filter.ExcludeAgentOwned = true
		tmpl = "system_memory_instructions.tmpl"
	}
	found, err := models.ListMemories(ctx, pool, memoryViewer(c), filter, "", contextInstructionLimit+1)
	if err != nil {
		slog.Warn("loading standing instructions for prompt", "tenant_id", c.TenantID, "error", err)
	}
	if len(found) == 0 {
		return ""
	}
	more := len(found) > contextInstructionLimit
	if more {
		found = found[:contextInstructionLimit]
	}
	var lines []string
	for i := range found {
		m := &found[i]
		line := "(" + m.ScopeLabel() + ") " + memorySnippet(m.Content, contextInstructionMax)
		if m.ExpiresAt != nil {
			line += " [until " + m.ExpiresAt.In(c.Location()).Format("2006-01-02") + "]"
		}
		lines = append(lines, line)
	}
	return renderPrompt(tmpl, map[string]any{
		"Instructions": lines, "More": more, "Limit": contextInstructionLimit,
	})
}

// relevantFacts is the remembered facts that bear on query (what the
// person just said), or the newest when query is empty; "" when there are
// none or the caller is a named agent, which has its index instead.
//
// Relevance picks the set; the set is then written oldest first. The text
// therefore changes only when a different set is picked, not whenever the
// ranking within it shifts.
func relevantFacts(ctx context.Context, pool *pgxpool.Pool, c *Caller, query string) string {
	if c.AgentUser {
		return ""
	}
	v := memoryViewer(c)
	f := models.MemoryFilter{ExcludeFeedback: true, ExcludeAgentOwned: true}
	limit := contextFactLimit
	if publicMemoryReader(c) {
		limit = contextFactLimitPublic
	}
	facts, err := models.RelevantMemories(ctx, pool, v, f, query, limit)
	if err != nil {
		slog.Warn("ranking memories for prompt; using the newest", "tenant_id", c.TenantID, "error", err)
		facts, _ = models.RelevantMemories(ctx, pool, v, f, "", limit)
	}
	if len(facts) == 0 {
		return ""
	}
	sort.Slice(facts, func(i, j int) bool {
		if !facts[i].CreatedAt.Equal(facts[j].CreatedAt) {
			return facts[i].CreatedAt.Before(facts[j].CreatedAt)
		}
		return facts[i].ID.String() < facts[j].ID.String()
	})
	var lines []string
	for i := range facts {
		line := memorySnippet(facts[i].Content, contextFactMax)
		if by := facts[i].NotedByAgent(); by != "" {
			// Not something a teammate said: weigh it accordingly.
			line += " (noted by agent " + by + ")"
		}
		lines = append(lines, line)
	}
	return renderPrompt("system_memory_facts.tmpl", map[string]any{"Facts": lines})
}

// RelevantFactsContext is the remembered-facts block for one message. The
// agent loop sends it as its own system block after the cached one, so a
// new message never invalidates the cached prompt.
func RelevantFactsContext(ctx context.Context, pool *pgxpool.Pool, c *Caller, query string) string {
	return relevantFacts(ctx, pool, c, query)
}

// memoryIndexSection is one scope's lines in an agent run's index.
type memoryIndexSection struct {
	Title string
	Lines []string
	More  int
}

// memoryIndex lists what an agent's run may read, a scope at a time,
// narrowest first. The same viewer the tools use decides what is in it,
// so the index never names a memory get_memory would refuse.
func memoryIndex(ctx context.Context, pool *pgxpool.Pool, c *Caller) string {
	v := memoryViewer(c)
	type want struct {
		title  string
		filter models.MemoryFilter
	}
	var wants []want
	if c.SubjectUserID != nil {
		wants = append(wants, want{"About the person this run is for (scope 'agent_user')", models.MemoryFilter{Class: models.MemoryClassAgentUser}})
	}
	wants = append(wants, want{"Yours (scope 'agent')", models.MemoryFilter{Class: models.MemoryClassAgent}})
	for _, id := range c.RoleIDs {
		wants = append(wants, want{"Role", models.MemoryFilter{Class: models.MemoryClassRole, RoleID: &id}})
	}
	wants = append(wants, want{"Everyone (scope 'tenant', read-only for you)", models.MemoryFilter{Class: models.MemoryClassTenant}})

	var sections []memoryIndexSection
	for _, w := range wants {
		found, err := models.ListMemories(ctx, pool, v, w.filter, "", MemoryScopeCap+1)
		if err != nil {
			slog.Warn("loading memory index", "tenant_id", c.TenantID, "scope", w.title, "error", err)
			continue
		}
		if len(found) == 0 {
			continue
		}
		sec := memoryIndexSection{Title: w.title}
		if w.filter.Class == models.MemoryClassRole {
			sec.Title = fmt.Sprintf("Role %s (scope '%s')", found[0].RoleName, found[0].RoleName)
		}
		if len(found) > MemoryScopeCap {
			sec.More, found = len(found)-MemoryScopeCap, found[:MemoryScopeCap]
		}
		for i := range found {
			sec.Lines = append(sec.Lines, memoryIndexLine(&found[i]))
		}
		sections = append(sections, sec)
	}
	return renderPrompt("system_memory_index.tmpl", map[string]any{"Sections": sections, "Cap": MemoryScopeCap})
}

// memoryIndexLine is one memory in the index: how to ask for it, what
// kind it is, and what it is for. A memory saved without a name is listed
// by id with the start of its body.
func memoryIndexLine(m *models.Memory) string {
	handle, about := m.Name, m.Description
	if handle == "" {
		handle = "(memory_id " + m.ID.String() + ")"
	}
	if about == "" {
		about = memorySnippet(m.Content, 100)
	}
	kind := m.Kind
	if kind == models.MemoryKindFeedback && m.AuthorIsAgent {
		// A standing instruction comes from a person. What an agent wrote
		// is its own note, and the index must not tell a run to obey it.
		kind = "note"
	}
	line := handle + " [" + kind + "] — " + about
	if by := m.NotedByAgent(); by != "" {
		line += " (noted by agent " + by + ")"
	}
	if m.ExpiresAt != nil {
		line += " (until " + m.ExpiresAt.UTC().Format("2006-01-02") + ")"
	}
	return line
}

func renderPrompt(name string, data any) string {
	out, err := prompts.Render(promptSet, name, data)
	if err != nil {
		panic(fmt.Errorf("services: %w", err))
	}
	return strings.TrimSpace(out)
}
