package services

import (
	"context"
	"embed"
	"fmt"
	"log/slog"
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
)

// memoryContext is the memory part of a system prompt, or "" when there
// is nothing to say.
//
// A named agent gets an index (name and description of everything its run
// may read) and opens bodies with get_memory. Everyone else gets their
// standing instructions in full, since an instruction only works if it is
// always in view, plus the few facts most relevant to query.
func memoryContext(ctx context.Context, pool *pgxpool.Pool, c *Caller, query string) string {
	if c.AgentUser {
		return memoryIndex(ctx, pool, c)
	}
	v := memoryViewer(c)
	// What agents hold about this person is for those agents; it stays
	// out of the person's own chats unless they ask for it.
	instructions, err := models.ListMemories(ctx, pool, v,
		models.MemoryFilter{Kind: models.MemoryKindFeedback, ExcludeAgentOwned: true}, "", contextInstructionLimit)
	if err != nil {
		slog.Warn("loading standing instructions for prompt", "tenant_id", c.TenantID, "error", err)
	}
	facts, err := models.RelevantMemories(ctx, pool, v,
		models.MemoryFilter{ExcludeFeedback: true, ExcludeAgentOwned: true}, query, contextFactLimit)
	if err != nil {
		slog.Warn("ranking memories for prompt; using the newest", "tenant_id", c.TenantID, "error", err)
		facts, _ = models.RelevantMemories(ctx, pool, v,
			models.MemoryFilter{ExcludeFeedback: true, ExcludeAgentOwned: true}, "", contextFactLimit)
	}
	if len(instructions) == 0 && len(facts) == 0 {
		return ""
	}
	var lines []string
	for i := range instructions {
		m := &instructions[i]
		line := "(" + m.ScopeLabel() + ") " + m.Content
		if m.ExpiresAt != nil {
			line += " [until " + m.ExpiresAt.In(c.Location()).Format("2006-01-02") + "]"
		}
		lines = append(lines, line)
	}
	var factLines []string
	for i := range facts {
		factLines = append(factLines, facts[i].Content)
	}
	return renderPrompt("system_memory_people.tmpl", map[string]any{"Instructions": lines, "Facts": factLines})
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
	line := handle + " [" + m.Kind + "] — " + about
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
