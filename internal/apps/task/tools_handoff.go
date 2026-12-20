package task

// The handoff-list tools and route_task, on both surfaces. One
// implementation each (handoffToolText, routeTool); the two handlers only
// parse and wrap. A person manages their own list; an agent never touches
// one.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/mcpauth"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

const (
	toolListHandoff   = "list_handoff_targets"
	toolAddHandoff    = "add_handoff_target"
	toolRemoveHandoff = "remove_handoff_target"
	toolRouteTask     = "route_task"
)

func init() {
	agentField := services.Field("string", "The agent's name.")
	taskTools = append(taskTools,
		services.ToolMeta{
			Name:        toolListHandoff,
			Effect:      services.EffectRead,
			Description: "List the agents your mail may be routed to (your handoff list). Only you can see or change it; agents cannot.",
			Schema:      services.Props(map[string]any{}),
		},
		services.ToolMeta{
			Name:   toolAddHandoff,
			Effect: services.EffectInternal,
			Description: "Let your mail be routed to an agent: put it on your handoff list. You can add only an agent you could assign a task to yourself " +
				"(it is on, and works in a role you are in). Do this only when the person asks.",
			Schema: services.PropsReq(map[string]any{"agent": agentField}, "agent"),
		},
		services.ToolMeta{
			Name:        toolRemoveHandoff,
			Effect:      services.EffectInternal,
			Description: "Take an agent off your handoff list, so your mail is no longer routed to it.",
			Schema:      services.PropsReq(map[string]any{"agent": agentField}, "agent"),
		},
		services.ToolMeta{
			Name:   toolRouteTask,
			Effect: services.EffectInternal,
			Description: "Only in a run about one person's mail, and only when a standing instruction from that person says to: hand a request to another agent. " +
				"Pass fields you extracted yourself, never the email's text: what is asked, who asked, a deadline, a title. Kit checks the agent is on the " +
				"person's handoff list, picks the team, and writes the task from your fields. A key you choose (short and stable for the same request, " +
				"e.g. \"downtown-dialog:2027-01\") makes a second email about it add a comment to the first task instead of a duplicate. " +
				"The reply is only \"created\" or \"commented\" and the title.",
			Schema: services.PropsReq(map[string]any{
				"target_agent": services.Field("string", "The agent the standing instruction names."),
				"key":          services.Field("string", fmt.Sprintf("Short stable string for this request (at most %d characters).", routeKeyMax)),
				"ask":          services.Field("string", fmt.Sprintf("What is asked, in your own words (at most %d characters). Not a quote of the email.", routeAskMax)),
				"deadline":     services.Field("string", "YYYY-MM-DD, if the request has one."),
				"asked_by":     services.Field("string", fmt.Sprintf("Name or email of who asked (at most %d characters).", routeAskedByMax)),
				"title":        services.Field("string", fmt.Sprintf("Task title (at most %d characters).", routeTitleMax)),
				"source_uid":   map[string]any{"type": "integer", "description": "The uid of the message of this batch the request came from. Pass it so a reply sent for the task threads under that message."},
			}, "target_agent", "key", "ask", "title"),
		},
	)
}

// handoffToolText runs one of the three list tools.
func handoffToolText(ctx context.Context, svc *TaskService, c *services.Caller, tool, agent string) (string, bool, error) {
	var text string
	var err error
	switch tool {
	case toolListHandoff:
		var list []HandoffTarget
		if list, err = svc.ListHandoffTargets(ctx, c); err == nil {
			text = FormatHandoffTargets(list)
		}
	case toolAddHandoff:
		var t *HandoffTarget
		if t, err = svc.AddHandoffTarget(ctx, c, agent); err == nil {
			text = fmt.Sprintf("Added %s. Your mail may now be routed to it, in the %s role, when a standing instruction of yours says to.", t.Name, t.Role)
		}
	case toolRemoveHandoff:
		var name string
		if name, err = svc.RemoveHandoffTarget(ctx, c, agent); err == nil {
			text = fmt.Sprintf("Removed %s. Your mail will no longer be routed to it.", name)
		}
	}
	if errors.Is(err, ErrHandoffPeopleOnly) || errors.Is(err, ErrHandoffNoSuchAgent) || errors.Is(err, ErrHandoffNotAssignable) {
		return err.Error() + ".", true, nil
	}
	return text, false, err
}

// routeTool is route_task.
func routeTool(ctx context.Context, svc *TaskService, c *services.Caller, in RouteInput, deadline string) (string, bool, error) {
	if deadline != "" {
		d, err := time.Parse("2006-01-02", deadline)
		if err != nil {
			return "Not routed: deadline must be YYYY-MM-DD.", true, nil
		}
		in.Deadline = &d
	}
	res, err := svc.RouteTask(ctx, c, in)
	return routeToolText(res, err)
}

func handoffAgentHandler(svc *TaskService, tool string) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		var inp struct {
			Agent string `json:"agent"`
		}
		if err := json.Unmarshal(input, &inp); err != nil {
			return "", fmt.Errorf("parsing input: %w", err)
		}
		text, _, err := handoffToolText(ec.Ctx, svc, ec.Caller(), tool, inp.Agent)
		return text, err
	}
}

func handleRouteTask(svc *TaskService) tools.HandlerFunc {
	return func(ec *tools.ExecContext, input json.RawMessage) (string, error) {
		var inp struct {
			Target    string `json:"target_agent"`
			Key       string `json:"key"`
			Ask       string `json:"ask"`
			Deadline  string `json:"deadline"`
			AskedBy   string `json:"asked_by"`
			Title     string `json:"title"`
			SourceUID uint32 `json:"source_uid"`
		}
		if err := json.Unmarshal(input, &inp); err != nil {
			return "", fmt.Errorf("parsing input: %w", err)
		}
		text, _, err := routeTool(ec.Ctx, svc, ec.Caller(), RouteInput{
			Target: inp.Target, Key: inp.Key, Ask: inp.Ask, AskedBy: inp.AskedBy, Title: inp.Title, SourceUID: inp.SourceUID,
		}, inp.Deadline)
		return text, err
	}
}

func mcpHandoffAgent(svc *TaskService, tool string) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		text, refused, err := handoffToolText(ctx, svc, caller, tool, req.GetString("agent", ""))
		return mcpText(text, refused, err)
	})
}

func mcpRouteTask(svc *TaskService) mcpserver.ToolHandlerFunc {
	return mcpauth.WithCaller(func(ctx context.Context, req mcp.CallToolRequest, caller *services.Caller) (*mcp.CallToolResult, error) {
		text, refused, err := routeTool(ctx, svc, caller, RouteInput{
			Target: req.GetString("target_agent", ""), Key: req.GetString("key", ""), Ask: req.GetString("ask", ""),
			AskedBy: req.GetString("asked_by", ""), Title: req.GetString("title", ""),
			SourceUID: uint32(max(req.GetInt("source_uid", 0), 0)),
		}, req.GetString("deadline", ""))
		return mcpText(text, refused, err)
	})
}

func mcpText(text string, refused bool, err error) (*mcp.CallToolResult, error) {
	if err != nil {
		return nil, err
	}
	if refused {
		return mcp.NewToolResultError(text), nil
	}
	return mcp.NewToolResultText(text), nil
}
