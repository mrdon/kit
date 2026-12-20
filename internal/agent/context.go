package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// JobContext provides metadata when the agent is running a scheduled job.
type JobContext struct {
	ID            uuid.UUID
	Description   string
	AuthorSlackID string
	AuthorName    string

	// Policy, when non-nil, is the job's capability manifest. The agent
	// copies it onto the ExecContext at build time so the registry
	// enforces allow-list / force-gate / pinned_args on every tool call
	// in this run. Nil means "no restrictions" — today's behaviour.
	Policy *models.Policy

	// Label names the job for attribution. Empty derives one from
	// Description, which suits a prompt but not a named agent.
	Label string

	// SkipTaskPrompt leaves the scheduled-job block (description and
	// author) out of the system prompt. A named agent's run brings its own
	// suffix and has no author to credit.
	SkipTaskPrompt bool

	// GateRoleScopes and GateResumeOnSkip are copied onto the ExecContext;
	// see tools.ExecContext for what they do to approval cards.
	GateRoleScopes   []string
	GateResumeOnSkip bool

	// SubjectUserID is the person a named agent's run is about, if any
	// (agent_runs.on_behalf_of). It picks the "agent + user" memory the
	// run sees in its prompt index and may use through the memory tools.
	SubjectUserID *uuid.UUID

	// RunTaskID is the task the run is working, if any.
	RunTaskID *uuid.UUID

	// GateBanner is a line put at the top of every approval card the run
	// raises (see tools.ExecContext.GateBanner).
	GateBanner string
}

// BuildSystemPrompt assembles the system prompt from platform rules, tenant info,
// user context, matching rules, skill catalog, and relevant memories.
func BuildSystemPrompt(ctx context.Context, pool *pgxpool.Pool, baseURL string, tenant *models.Tenant, user *models.User, taskCtx *JobContext) string {
	return BuildSystemPromptFor(ctx, pool, baseURL, tenant, user, taskCtx, "")
}

// BuildSystemPromptFor is BuildSystemPrompt for a turn with a message:
// userText picks which remembered facts are relevant enough to include.
func BuildSystemPromptFor(ctx context.Context, pool *pgxpool.Pool, baseURL string, tenant *models.Tenant, user *models.User, taskCtx *JobContext, userText string) string {
	return buildSystemPrompt(ctx, pool, baseURL, tenant, user, taskCtx, userText, true).Text()
}

// SystemPrompt is a system prompt in the two parts the loop sends.
// Stable changes only when the tenant's setup or knowledge does, and is
// cached. Facts is what was remembered that bears on this one message; it
// goes in its own block after the cached one, so a new message never
// costs the cache.
type SystemPrompt struct {
	Stable string
	Facts  string
}

// Text is the whole prompt as one string.
func (p SystemPrompt) Text() string {
	if p.Facts == "" {
		return p.Stable
	}
	return p.Stable + "\n\n" + p.Facts
}

// buildSystemPrompt assembles the prompt for a person's conversation, a
// job or a named agent's run. canSaveMemory says whether the run has the
// memory tools: the guidance on taking a standing instruction tells the
// model to call save_memory and search_memories, and a run clamped to
// other tools (the name-prefix handoff) must not be told to call what it
// doesn't have.
func buildSystemPrompt(ctx context.Context, pool *pgxpool.Pool, baseURL string, tenant *models.Tenant, user *models.User, taskCtx *JobContext, userText string, canSaveMemory bool) SystemPrompt {
	parts := []string{
		mustRender("system_platform_identity.tmpl", map[string]any{"TenantName": tenant.Name}),
		mustRender("system_slack_output.tmpl", nil),
		mustRender("system_gated_tools.tmpl", nil),
		mustRender("system_require_approval.tmpl", nil),
		mustRender("system_workspace_urls.tmpl", map[string]any{
			"MCPURL":      baseURL + "/" + tenant.Slug + "/mcp",
			"AppURL":      baseURL + "/" + tenant.Slug + "/",
			"AppLoginURL": baseURL + "/" + tenant.Slug + "/login",
		}),
	}

	// User display info (Slack-specific)
	displayName := user.SlackUserID
	if user.DisplayName != nil {
		displayName = *user.DisplayName
	}
	userTZ := user.Timezone
	if userTZ == "" {
		userTZ = tenant.Timezone
	}

	cr, _ := services.NewRoleService(pool).ResolveCallerRoles(ctx, tenant, user.ID)
	isAdmin := slices.Contains(cr.Names, models.RoleAdmin)

	parts = append(parts, fmt.Sprintf("Current user: %s (admin: %v, timezone: %s)", displayName, isAdmin, userTZ))

	// Setup status
	if !tenant.SetupComplete {
		if isAdmin {
			parts = append(parts, mustRender("system_onboarding_rules.tmpl", nil))
		} else {
			parts = append(parts, "This organization is still being set up. Let the user know to contact their admin for setup help.")
		}
	}

	// Shared knowledge context (rules, skills, memories)
	caller := services.NewUserCaller(tenant, user, cr)
	if caller.AgentUser && taskCtx != nil {
		// A named agent's memory index includes what it holds about the
		// run's subject, and nobody else.
		caller.SubjectUserID = taskCtx.SubjectUserID
	}
	parts = append(parts, services.BuildStableKnowledgeContext(ctx, pool, caller, tenant))
	if !caller.AgentUser && taskCtx == nil && canSaveMemory {
		// Only a conversation with a person takes standing instructions.
		// A scheduled job reads text nobody vetted
		// and has nobody to ask, and a named agent's run prompt covers
		// memory itself.
		parts = append(parts, mustRender("system_standing_instructions.tmpl", nil))
	}

	// Job scheduling guidance (Slack-specific)
	parts = append(parts, mustRender("system_scheduling_guidance.tmpl", nil))

	// App system prompts (only for apps enabled for this tenant)
	if appPrompts := apps.SystemPromptsFor(ctx, tenant.ID); appPrompts != "" {
		parts = append(parts, appPrompts)
	}

	// Scheduled job context
	if taskCtx != nil && !taskCtx.SkipTaskPrompt {
		parts = append(parts, mustRender("system_task_execution.tmpl", map[string]any{
			"Description":   taskCtx.Description,
			"AuthorName":    taskCtx.AuthorName,
			"AuthorSlackID": taskCtx.AuthorSlackID,
		}))
	}

	return SystemPrompt{
		Stable: strings.Join(parts, "\n\n"),
		Facts:  services.RelevantFactsContext(ctx, pool, caller, userText),
	}
}

// BuildWidgetSystemPrompt assembles the system prompt for an anonymous
// website-widget conversation. Composed from a strict subset of the
// templates BuildSystemPrompt uses: identity + knowledge context
// (filtered to drop builtin Kit skills) + the widget-specific rules
// that constrain answers to skill/rule/memory/calendar knowledge.
//
// Slack-output, gated-tools, approval, scheduling, and app-system
// prompts are deliberately omitted — none of them apply on the widget
// surface and they would only confuse the model about what to do.
func BuildWidgetSystemPrompt(ctx context.Context, pool *pgxpool.Pool, tenant *models.Tenant, question string) string {
	return buildWidgetSystemPrompt(ctx, pool, tenant, question).Text()
}

func buildWidgetSystemPrompt(ctx context.Context, pool *pgxpool.Pool, tenant *models.Tenant, question string) SystemPrompt {
	caller := services.NewWidgetCaller(tenant)
	return SystemPrompt{
		Stable: mustRender("system_widget.tmpl", map[string]any{"TenantName": tenant.Name}) + "\n\n" +
			services.BuildStableKnowledgeContext(ctx, pool, caller, tenant),
		Facts: services.RelevantFactsContext(ctx, pool, caller, question),
	}
}

// BuildDeviceSystemPrompt is the system prompt for chat from a paired
// device: staff asking at a shared screen, answered from the knowledge the
// device's roles can see.
func BuildDeviceSystemPrompt(ctx context.Context, pool *pgxpool.Pool, tenant *models.Tenant, device *models.Actor, question string) string {
	return buildDeviceSystemPrompt(ctx, pool, tenant, device, question).Text()
}

func buildDeviceSystemPrompt(ctx context.Context, pool *pgxpool.Pool, tenant *models.Tenant, device *models.Actor, question string) SystemPrompt {
	cr, _ := services.NewRoleService(pool).ResolveDeviceRoles(ctx, tenant.ID, device.ID)
	caller := services.NewDeviceCaller(tenant, device, cr)
	return SystemPrompt{
		Stable: mustRender("system_device.tmpl", map[string]any{"TenantName": tenant.Name, "DeviceLabel": device.Label}) + "\n\n" +
			services.BuildStableKnowledgeContext(ctx, pool, caller, tenant),
		Facts: services.RelevantFactsContext(ctx, pool, caller, question),
	}
}

// hasMemoryTools reports whether a run can call save_memory: it can
// unless its tools are clamped to a list that leaves it out.
func hasMemoryTools(in RunInput) bool {
	for _, only := range [][]string{in.OnlyTools, in.WidgetAllowedTools} {
		if len(only) > 0 && !slices.Contains(only, "save_memory") {
			return false
		}
	}
	return true
}
