package task

// find_similar_tasks and cancel_task on both surfaces, and create_task in
// a run about one person. Each tool has one implementation here; the two
// handlers only parse and wrap.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

const (
	toolFindSimilarTasks = "find_similar_tasks"
	toolCancelTask       = "cancel_task"
)

func init() {
	taskTools = append(taskTools,
		services.ToolMeta{
			Name:   toolFindSimilarTasks,
			Effect: services.EffectRead,
			Description: "Find existing tasks like something you are about to create, open or closed, best match first. Use it before creating a task " +
				"from an email or a request so you don't duplicate one that exists, was finished, or was cancelled on purpose. " +
				"Pass the sender or person, and the topic, as plain words.",
			Schema: services.PropsReq(map[string]any{
				"query": services.Field("string", "Who and what, as plain words: e.g. \"Acme invoice keg order March\"."),
				"limit": map[string]any{"type": "integer", "description": "Most tasks to return (default 8, max 25)."},
			}, "query"),
		},
		services.ToolMeta{
			Name:   toolCancelTask,
			Effect: services.EffectInternal,
			Description: "Cancel a task, saying why. If the task was made from an email by an inbox-triage agent and you are the person whose inbox it was, " +
				"the reply offers to have that agent ignore similar mail from now on: ask the person, and if they say yes call this again with " +
				"ignore_similar=true. Kit then saves the rule itself, for that agent, about that person only.",
			Schema: services.PropsReq(map[string]any{
				"task_id":        services.Field("string", "The task UUID"),
				"reason":         services.Field("string", "Why it is being cancelled, in the person's words. Kept on the task."),
				"ignore_similar": map[string]any{"type": "boolean", "description": "True only after the person has said yes to ignoring similar mail. Works on a task that is already cancelled."},
			}, "task_id"),
		},
	)
}

// findSimilarTool is find_similar_tasks.
func findSimilarTool(ctx context.Context, svc *TaskService, c *services.Caller, query string, limit int) (string, error) {
	if strings.TrimSpace(query) == "" {
		return "query is required: who and what, as plain words.", nil
	}
	found, err := svc.FindSimilar(ctx, c, query, limit)
	if err != nil {
		return "", err
	}
	return FormatSimilarTasks(found), nil
}

// cancelTool is cancel_task. refused is true when the text is a refusal.
func cancelTool(ctx context.Context, svc *TaskService, c *services.Caller, taskRef, reason string, ignoreSimilar bool) (text string, refused bool, err error) {
	taskID, perr := uuid.Parse(strings.TrimSpace(taskRef))
	if perr != nil {
		return "Invalid task ID.", true, nil
	}
	res, err := svc.CancelWithReason(ctx, c, taskID, reason, ignoreSimilar)
	if err != nil {
		if msg, _, ok := mapTaskError(err, c, ""); ok {
			return msg, true, nil
		}
		return "", false, err
	}
	return formatCancel(res, ignoreSimilar), false, nil
}

func formatCancel(res *CancelResult, askedToIgnore bool) string {
	out := fmt.Sprintf("Cancelled task [%s]: %s", res.Task.ID, res.Task.Title)
	if res.WasCancelled {
		out = fmt.Sprintf("Task [%s] was already cancelled: %s", res.Task.ID, res.Task.Title)
	}
	switch {
	case res.Rule != "":
		out += fmt.Sprintf("\n\nSaved for %s, about you only: %s\nYou can see or remove it with search_memories (scope agent_user, agent %q).", res.AgentName, res.Rule, res.AgentName)
	case askedToIgnore && res.Source == nil:
		out += "\n\nNothing was saved: this task did not come from an email an inbox-triage agent read."
	case askedToIgnore:
		out += "\n\nNothing was saved: only the person whose inbox the email was in can tell the agent to ignore similar mail."
	case res.CanTeach:
		out += fmt.Sprintf("\n\nThis task was made by %s from an email in your inbox, from %q, subject %q. "+
			"Should %s ignore similar mail from now on? If yes, call cancel_task again with the same task_id, the reason, and ignore_similar=true.",
			res.AgentName, res.Source.From, res.Source.Subject, res.AgentName)
	}
	return out
}

func handleFindSimilarTasks(svc *TaskService) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		var inp struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(input, &inp); err != nil {
			return "", fmt.Errorf("parsing input: %w", err)
		}
		return findSimilarTool(ec.Ctx, svc, ec.Caller(), inp.Query, inp.Limit)
	}
}

func handleCancelTask(svc *TaskService) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		var inp struct {
			TaskID        string `json:"task_id"`
			Reason        string `json:"reason"`
			IgnoreSimilar bool   `json:"ignore_similar"`
		}
		if err := json.Unmarshal(input, &inp); err != nil {
			return "", fmt.Errorf("parsing input: %w", err)
		}
		text, _, err := cancelTool(ec.Ctx, svc, ec.Caller(), inp.TaskID, inp.Reason, inp.IgnoreSimilar)
		return text, err
	}
}

func mcpFindSimilarTasks(svc *TaskService) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		text, err := findSimilarTool(ctx, svc, caller, req.GetString("query", ""), req.GetInt("limit", 0))
		if err != nil {
			return nil, err
		}
		return mcp.NewToolResultText(text), nil
	})
}

func mcpCancelTask(svc *TaskService) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		text, refused, err := cancelTool(ctx, svc, caller, req.GetString("task_id", ""), req.GetString("reason", ""), req.GetBool("ignore_similar", false))
		if err != nil {
			return nil, err
		}
		if refused {
			return mcp.NewToolResultError(text), nil
		}
		return mcp.NewToolResultText(text), nil
	})
}

// createForSubjectTool is create_task in a run about one person: the
// role and assignee the model passed are not read at all.
func createForSubjectTool(ctx context.Context, svc *TaskService, c *services.Caller, in CreateInput, sourceEmailUID uint32) (string, error) {
	t, err := svc.CreateForSubject(ctx, c, in, sourceEmailUID)
	switch {
	case errors.Is(err, ErrDuplicateTask):
		return fmt.Sprintf("Skipped: a task already exists for this email (uid %d): [%s] %s (status: %s). Not creating a duplicate.",
			sourceEmailUID, t.ID, t.Title, t.Status), nil
	case errors.Is(err, errNotInBatch):
		return fmt.Sprintf("Not created: uid %d is not one of the messages in this run's batch. source_email_uid must be the uid of a message "+
			"from the list this run was given; a number found anywhere else is not accepted.", sourceEmailUID), nil
	case errors.Is(err, errRunQuota):
		return "Not created: this run has already made as many tasks as its batch allows. Finish with what you have and say so in the briefing.", nil
	case errors.Is(err, ErrSubjectHasNoRole):
		return "Not created: this person is in several roles and has not chosen a primary one, so Kit cannot tell which team the task belongs to. " +
			"Do not retry. Say in your briefing that they need to set a primary role for their mail to become tasks.", nil
	case errors.Is(err, ErrInvalidPriority):
		return fmt.Sprintf("Invalid priority. Use one of: %s.", strings.Join(Priorities, ", ")), nil
	case err != nil:
		return "", fmt.Errorf("creating task: %w", err)
	}
	return fmt.Sprintf("Created task [%s]: %s (in this person's team, assigned to them)", t.ID, t.Title), nil
}
