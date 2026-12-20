package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/scheduler"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// ServerHolder wraps the MCPServer so external code can reach the registered server.
type ServerHolder struct {
	Server *mcpserver.MCPServer
	pool   *pgxpool.Pool
	svc    *services.Services
	agent  *agent.Agent
	enc    *crypto.Encryptor
	sched  *scheduler.Scheduler
}

// NewServer creates an MCP server with all tools registered at the server level.
// Each handler resolves the authenticated caller from ctx at call time via the
// mcpauth.WithCaller wrapper, so restarts don't wipe client-visible tool state.
// Admin-only tools are hidden from non-admins via a ToolFilter on tools/list;
// role-gated tools (ToolMeta.VisibleToRoles) are hidden from callers who hold
// none of the listed roles. The service layer still enforces authorization
// independently — the filter is a discovery-only surface.
func NewServer(pool *pgxpool.Pool, svc *services.Services, a *agent.Agent, enc *crypto.Encryptor, sched *scheduler.Scheduler) *ServerHolder {
	sh := &ServerHolder{pool: pool, svc: svc, agent: a, enc: enc, sched: sched}

	adminOnly, roleGated := collectToolVisibility()

	// Populated by buildAllTools below; read at request time by the tool
	// filter to hide a disabled app's tools from tools/list per tenant.
	var appByTool map[string]string

	sh.Server = mcpserver.NewMCPServer(
		"kit",
		"1.0.0",
		mcpserver.WithToolCapabilities(true),
		mcpserver.WithResourceCapabilities(true, false),
		mcpserver.WithToolFilter(func(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
			caller := auth.CallerFromContext(ctx)
			filtered := make([]mcp.Tool, 0, len(tools))
			for _, t := range tools {
				if adminOnly[t.Name] && (caller == nil || !caller.IsAdmin) {
					continue
				}
				if roles, ok := roleGated[t.Name]; ok {
					if caller == nil || !anyRoleIntersect(caller.Roles, roles) {
						continue
					}
				}
				if app := appByTool[t.Name]; app != "" && caller != nil && !apps.IsEnabled(ctx, caller.TenantID, app) {
					continue
				}
				filtered = append(filtered, t)
			}
			return filtered
		}),
	)

	registerResources(sh.Server, pool, svc)

	tools, abt := buildAllTools(pool, svc, a, enc, sched, a.LLM())
	appByTool = abt
	sh.Server.AddTools(tools...)

	toolNames := make([]string, len(tools))
	for i, t := range tools {
		toolNames[i] = t.Tool.Name
	}
	slog.Info("mcp server tools registered", "tool_count", len(tools), "tools", toolNames)

	return sh
}

// buildAllTools collects every MCP tool — core + app-contributed — into a single
// slice for server-level registration. Handlers resolve the caller per request.
// llm is threaded in for handlers that do one-shot Claude calls (e.g. the
// create_task classifier); groups that don't need it ignore the param.
func buildAllTools(pool *pgxpool.Pool, svc *services.Services, a *agent.Agent, enc *crypto.Encryptor, sched *scheduler.Scheduler, llm *anthropic.Client) ([]mcpserver.ServerTool, map[string]string) {
	type handlerFn func(string, *pgxpool.Pool, *services.Services) mcpserver.ToolHandlerFunc
	// Uniform shim so every handler can be invoked with the same arg set,
	// regardless of whether it uses llm. Special-cased groups (JobTools)
	// register their handler directly below.
	wrap := func(h handlerFn) func(string, *pgxpool.Pool, *services.Services, *anthropic.Client) mcpserver.ToolHandlerFunc {
		return func(name string, pool *pgxpool.Pool, svc *services.Services, _ *anthropic.Client) mcpserver.ToolHandlerFunc {
			return h(name, pool, svc)
		}
	}
	allMetas := []struct {
		metas   []services.ToolMeta
		handler func(string, *pgxpool.Pool, *services.Services, *anthropic.Client) mcpserver.ToolHandlerFunc
	}{
		{services.SkillTools, wrap(skillMCPHandler)},
		{services.RuleTools, wrap(ruleMCPHandler)},
		{services.MemoryTools, wrap(memoryMCPHandler)},
		{services.RoleTools, wrap(roleMCPHandler)},
		{services.JobTools, withScriptJobs(jobMCPHandler)},
		{services.TenantTools, wrap(tenantMCPHandler)},
		{services.UserTools, wrap(userMCPHandler)},
		{services.SessionTools, wrap(sessionMCPHandler)},
		{services.FileTools, wrap(fileMCPHandler)},
		{services.ScriptTools, wrap(scriptMCPHandler)},
	}

	var out []mcpserver.ServerTool
	for _, group := range allMetas {
		for _, meta := range group.metas {
			schema := services.InjectRequireApprovalSchema(meta.Schema)
			schemaJSON, _ := json.Marshal(schema)
			tool := mcp.NewToolWithRawSchema(meta.Name, meta.Description, schemaJSON)
			inner := group.handler(meta.Name, pool, svc, llm)
			out = append(out, mcpserver.ServerTool{
				Tool:    tool,
				Handler: gatedMCP(meta.Name, inner),
			})
		}
	}
	// purge_kept_file and approve_script are gated on every call.
	out = append(out, purgeFileServerTool(), approveScriptServerTool(svc))
	// App-contributed tools already have their own schemas; inject + wrap
	// them too so require_approval works consistently across surfaces. The
	// appName threads per-tenant enablement gating into each handler.
	appTools, appByTool := apps.BuildMCPTools(pool, svc)
	for _, t := range appTools {
		out = append(out, wrapAppTool(t, appByTool[t.Tool.Name]))
	}

	// run_task needs agent + enc + scheduler, registered separately from the standard loop
	out = append(out, wrapAppTool(buildRunTaskTool(pool, svc, a, enc, sched), ""))
	// get_job_status reads the session log a run_job call writes to.
	out = append(out, wrapAppTool(buildGetJobStatusTool(pool, svc), ""))

	return out, appByTool
}

// purgeFileServerTool registers purge_kept_file: see alwaysGatedMCP.
func purgeFileServerTool() mcpserver.ServerTool {
	purge := services.PurgeFileTool
	schema, _ := json.Marshal(purge.Schema)
	return mcpserver.ServerTool{
		Tool:    mcp.NewToolWithRawSchema(purge.Name, purge.Description, schema),
		Handler: alwaysGatedMCP(purge.Name, purge.AdminOnly, tools.GateCardPreview{Title: "Purge a kept file for good?"}),
	}
}

// wrapAppTool re-marshals the tool's already-registered schema with the
// require_approval field injected, and wraps its handler with the gate
// middleware. App-supplied tools arrive with a raw-JSON schema (set on
// RawInputSchema by mcp.NewToolWithRawSchema) rather than the typed
// InputSchema struct, so we read RawInputSchema first and fall back to
// marshaling InputSchema for tools built with mcp.NewTool.
func wrapAppTool(t mcpserver.ServerTool, appName string) mcpserver.ServerTool {
	if t.Tool.Name == "grant_delegation" {
		t.Handler = grantDelegationMCP(func(ctx context.Context, c *services.Caller, agent, perm string) (tools.GateCardPreview, json.RawMessage, string, error) {
			return task.Service().GrantCard(ctx, c, agent, perm)
		})
	}
	var schemaBytes []byte
	if len(t.Tool.RawInputSchema) > 0 {
		schemaBytes = t.Tool.RawInputSchema
	} else {
		// NewTool path: marshal the typed schema to raw JSON so we can
		// inject and re-attach.
		b, err := json.Marshal(t.Tool.InputSchema)
		if err == nil {
			schemaBytes = b
		}
	}
	if len(schemaBytes) > 0 {
		var schema map[string]any
		if err := json.Unmarshal(schemaBytes, &schema); err == nil {
			schema = services.InjectRequireApprovalSchema(schema)
			if updated, err := json.Marshal(schema); err == nil {
				t.Tool = mcp.NewToolWithRawSchema(t.Tool.Name, t.Tool.Description, updated)
			}
		}
	}
	t.Handler = gatedMCP(t.Tool.Name, gateAppEnablement(appName, t.Handler))
	return t
}

// gateAppEnablement rejects an app tool when the app is disabled for the
// caller's tenant — call-time enforcement so disabling an app blocks its MCP
// tools even if a client cached them from a stale tools/list. Tools belonging
// to non-toggleable (core) apps or to no app at all always run.
func gateAppEnablement(appName string, inner mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	if !apps.IsToggleable(appName) {
		return inner
	}
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		caller := auth.CallerFromContext(ctx)
		if caller != nil && !apps.IsEnabled(ctx, caller.TenantID, appName) {
			return mcp.NewToolResultError(fmt.Sprintf("the %s app is disabled for this workspace", appName)), nil
		}
		return inner(ctx, req)
	}
}

// collectToolVisibility walks every core service ToolMeta group plus each
// registered app's ToolMetas, producing two maps for the tools/list filter:
//
//   - adminOnly: tool names that should be hidden from non-admin callers
//   - roleGated: tool name → visible_to_roles; tool is hidden from callers
//     that hold none of the listed roles. Empty lists are not recorded
//     (empty means "visible to all subject to AdminOnly").
func collectToolVisibility() (adminOnly map[string]bool, roleGated map[string][]string) {
	adminOnly = map[string]bool{}
	roleGated = map[string][]string{}
	groups := [][]services.ToolMeta{
		services.SkillTools, services.RuleTools, services.MemoryTools,
		services.RoleTools, services.JobTools, services.TenantTools,
		services.UserTools, services.SessionTools, services.FileTools,
		services.ScriptTools, {services.PurgeFileTool}, {services.ApproveScriptTool},
	}
	record := func(m services.ToolMeta) {
		if m.AdminOnly {
			adminOnly[m.Name] = true
		}
		if len(m.VisibleToRoles) > 0 {
			roleGated[m.Name] = m.VisibleToRoles
		}
	}
	for _, g := range groups {
		for _, m := range g {
			record(m)
		}
	}
	for _, a := range apps.All() {
		for _, m := range a.ToolMetas() {
			record(m)
		}
	}
	return adminOnly, roleGated
}

// anyRoleIntersect reports whether caller holds at least one of the listed
// roles. Duplicates the registry's helper to keep mcp free of a
// tools-package import (the current MCP package deliberately stays narrow).
func anyRoleIntersect(have, want []string) bool {
	if len(have) == 0 || len(want) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(have))
	for _, r := range have {
		set[r] = struct{}{}
	}
	for _, r := range want {
		if _, ok := set[r]; ok {
			return true
		}
	}
	return false
}
