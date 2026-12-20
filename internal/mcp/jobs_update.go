package mcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/services"
)

// handleMCPUpdateJob is update_job over MCP: the same inputs, checks and
// refusals as the agent tool (tools.handleUpdateTask).
func handleMCPUpdateJob(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller, svc *services.Services) (*mcp.CallToolResult, error) {
	idStr, _ := req.RequireString("id")
	jobID, err := uuid.Parse(idStr)
	if err != nil {
		return mcp.NewToolResultError("Invalid job id."), nil
	}
	if req.GetBool("delete", false) {
		return mcpDeleteJob(ctx, caller, svc, jobID)
	}
	desc := req.GetString("description", "")
	policy, perr := policyFromMCP(req)
	if perr != "" {
		return mcp.NewToolResultError(perr), nil
	}
	update := services.UpdateInput{}
	if desc != "" {
		update.Description = &desc
	}
	if s, ok := req.GetArguments()["skill_name"].(string); ok {
		update.SkillName = &s
	}
	update.Policy = policy
	if cron := req.GetString("cron_expr", ""); cron != "" {
		update.CronExpr = &cron
	}
	if update.Empty() {
		return mcp.NewToolResultError(services.JobUpdateNothing), nil
	}
	err = svc.Jobs.Update(ctx, caller, jobID, update)
	if msg, refused := services.JobScheduleRefusal(err); refused {
		return mcp.NewToolResultError(msg), nil
	}
	if errors.Is(err, services.ErrNotFound) {
		if update.SkillName != nil && *update.SkillName != "" {
			return mcp.NewToolResultError(fmt.Sprintf("Job not found, or skill %q not found.", *update.SkillName)), nil
		}
		return mcp.NewToolResultError("Job not found."), nil
	}
	if err != nil {
		return nil, err
	}
	return mcp.NewToolResultText("Job updated."), nil
}

func mcpDeleteJob(ctx context.Context, caller *services.Caller, svc *services.Services, jobID uuid.UUID) (*mcp.CallToolResult, error) {
	err := svc.Jobs.Delete(ctx, caller, jobID)
	if msg, refused := services.JobScheduleRefusal(err); refused {
		return mcp.NewToolResultError(msg), nil
	}
	if errors.Is(err, services.ErrNotFound) {
		return mcp.NewToolResultError("Job not found."), nil
	}
	if err != nil {
		return nil, err
	}
	return mcp.NewToolResultText("Job deleted."), nil
}
