package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/skills"
)

// BuildKnowledgeContext assembles the knowledge-relevant parts of the system context:
// business info, user roles, rules, skill catalog, and memories.
// This is shared between the Slack agent prompt and MCP resource.
// It does NOT include Slack-specific instructions or formatting rules.
func BuildKnowledgeContext(ctx context.Context, pool *pgxpool.Pool, c *Caller, tenant *models.Tenant) string {
	return BuildKnowledgeContextFor(ctx, pool, c, tenant, "")
}

// BuildKnowledgeContextFor is BuildKnowledgeContext for a turn that has
// something to be relevant to: query is what the person just said (or the
// job's instructions), and picks which remembered facts are included. A
// named agent's run gets its memory index instead; see memoryContext.
func BuildKnowledgeContextFor(ctx context.Context, pool *pgxpool.Pool, c *Caller, tenant *models.Tenant, query string) string {
	var parts []string

	// Business context
	if tenant.BusinessType != nil && *tenant.BusinessType != "" {
		parts = append(parts, "Business type: "+*tenant.BusinessType)
	}
	parts = append(parts, "Business timezone: "+tenant.Timezone)

	// User context
	parts = append(parts, fmt.Sprintf("User roles: %s (admin: %v)", strings.Join(c.Roles, ", "), c.IsAdmin))
	if len(c.Roles) == 0 {
		parts = append(parts, "User has no assigned roles.")
	}

	// Rules (scope-filtered)
	rules, _ := models.GetRulesForContext(ctx, pool, c.TenantID, c.UserID, c.RoleIDs)
	if len(rules) > 0 {
		parts = append(parts, "\n## Rules")
		for _, r := range rules {
			parts = append(parts, "- "+r.Content)
		}
	}

	// Skill catalog (scope-filtered + built-ins). HideBuiltinSkills (set by
	// the anonymous website widget) must suppress built-ins here too — the
	// tool path honours it, and this prompt-injection path has to match, or
	// Kit's own product docs leak into public widget answers.
	dbSkills, _ := models.GetSkillCatalog(ctx, pool, c.TenantID, c.UserID, c.RoleIDs)
	var builtinSkills []skills.BuiltinSkill
	if !c.HideBuiltinSkills {
		builtinSkills = skills.VisibleBuiltins(c.IsAdmin)
	}
	if len(dbSkills) > 0 || len(builtinSkills) > 0 {
		parts = append(parts, buildSkillCatalog(dbSkills, builtinSkills))
	}

	// Memory (scope-filtered in SQL)
	if mem := memoryContext(ctx, pool, c, query); mem != "" {
		parts = append(parts, mem)
	}

	return strings.Join(parts, "\n\n")
}

func buildSkillCatalog(dbSkills []models.Skill, builtinSkills []skills.BuiltinSkill) string {
	var b strings.Builder
	b.WriteString("\n## Available Knowledge\n")
	b.WriteString("To read a skill's full content, use the `load_skill` tool with the skill's ID or name.\n")
	b.WriteString("To search across skills, use the `search_skills` tool.\n")
	for _, s := range builtinSkills {
		fmt.Fprintf(&b, "- [builtin] %s — %s\n", s.Name, s.Description)
	}
	for _, s := range dbSkills {
		fmt.Fprintf(&b, "- [%s] %s — %s\n", s.ID, s.Name, s.Description)
	}
	return b.String()
}
