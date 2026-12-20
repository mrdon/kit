package agents

// What a run is told: the system suffix (who the agent is) and the user
// message (the task and its history).

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
)

// runSystemSuffix renders who the agent is. replyTo says where its
// reply_in_thread posts: replyToThread, replyToChannel, or "" for nowhere.
func (a *AgentsApp) runSystemSuffix(ctx context.Context, rc *runCtx, replyTo string) string {
	names, err := models.GetUserRoleNames(ctx, a.pool, rc.tenant.ID, rc.user.ID)
	if err != nil || len(names) == 0 {
		names = []string{models.RoleMember}
	}
	return mustRender("system_agent_run.tmpl", map[string]any{
		"Name":    rc.agent.Name,
		"Charter": rc.agent.Description,
		"Roles":   strings.Join(names, ", "),
		"ReplyTo": replyTo,
		"Files":   a.svc.filesPrompt(ctx, rc.run),
		"Scripts": a.svc.scriptsPrompt(ctx, rc.run),
	})
}

// runUserText is the message that starts a stretch. A fresh run gets the
// task and its whole log; a resumed one already has that in its session
// and only needs telling that the card was answered.
func (a *AgentsApp) runUserText(ctx context.Context, rc *runCtx, roleName string) (string, error) {
	c, err := a.svc.agentCaller(ctx, rc.tenant.ID, rc.user.ID)
	if err != nil {
		return "", err
	}
	if rc.recovery != nil {
		return recoveredText(rc.recovery), nil
	}
	events, err := task.Service().History(ctx, c, rc.task.ID, historyLimit)
	if err != nil {
		return "", fmt.Errorf("loading task history: %w", err)
	}
	if rc.resumed {
		// The session already holds the task as it was. What it can't
		// hold is what people wrote while the run sat waiting.
		return mustRender("user_agent_resume.tmpl", map[string]any{
			"Since": a.formatHistory(ctx, rc.tenant.ID, othersSince(events, rc.run)),
		}), nil
	}
	n, err := countRunsOnTask(ctx, a.pool, rc.tenant.ID, rc.user.ID, rc.task.ID)
	if err != nil {
		return "", err
	}
	t := rc.task
	due := ""
	if t.DueDate != nil {
		due = t.DueDate.Format("2006-01-02")
	}
	return mustRender("user_agent_task.tmpl", map[string]any{
		"Trigger":       rc.run.Trigger,
		"Title":         t.Title,
		"TaskID":        t.ID.String(),
		"Role":          roleName,
		"Status":        t.Status,
		"Priority":      t.Priority,
		"DueDate":       due,
		"RequestedBy":   a.userName(ctx, rc.tenant.ID, rc.run.RequestedBy),
		"OnBehalfOf":    a.userName(ctx, rc.tenant.ID, rc.run.OnBehalfOf),
		"BlockedReason": t.BlockedReason,
		"Description":   t.Description,
		"History":       a.formatHistory(ctx, rc.tenant.ID, events),
		"RunNumber":     n,
		"MaxRuns":       rc.agent.MaxRunsPerTask,
		"Payload":       rc.payload,
	}), nil
}

// formatHistory renders the activity log with who wrote each entry: an
// agent reading its own earlier summary needs to know it was its own.
func (a *AgentsApp) formatHistory(ctx context.Context, tenantID uuid.UUID, events []task.TaskEvent) string {
	names := map[uuid.UUID]string{}
	var b strings.Builder
	for _, e := range events {
		who := "Kit"
		if e.AuthorID != nil {
			if _, ok := names[*e.AuthorID]; !ok {
				names[*e.AuthorID] = a.userName(ctx, tenantID, e.AuthorID)
			}
			if names[*e.AuthorID] != "" {
				who = names[*e.AuthorID]
			}
		}
		if e.FromSlack() {
			// Where it was said is ours to add, outside the person's words.
			who += " (replying in the Slack thread)"
		}
		fmt.Fprintf(&b, "[%s] %s: ", e.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"), who)
		switch e.EventType {
		case "comment":
			b.WriteString(e.Content)
		case "status_change":
			fmt.Fprintf(&b, "status %s → %s", e.OldValue, e.NewValue)
			if e.Content != "" {
				fmt.Fprintf(&b, " (%s)", e.Content)
			}
		default:
			fmt.Fprintf(&b, "%s %s → %s", strings.ReplaceAll(e.EventType, "_", " "), e.OldValue, e.NewValue)
		}
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}

// userName returns a user's display name, or "" if there is none.
func (a *AgentsApp) userName(ctx context.Context, tenantID uuid.UUID, id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	u, err := models.GetUserByID(ctx, a.pool, tenantID, *id)
	if err != nil || u == nil || u.DisplayName == nil {
		return ""
	}
	name := *u.DisplayName
	if u.IsAgent {
		name += " (agent)"
	}
	return name
}

// othersSince picks the log entries written by anyone but the agent since
// its run stopped to wait.
func othersSince(events []task.TaskEvent, run *Run) []task.TaskEvent {
	if run.WaitingSince == nil {
		return nil
	}
	var out []task.TaskEvent
	for _, e := range events {
		mine := e.AuthorID != nil && *e.AuthorID == run.AgentUserID
		if !mine && e.CreatedAt.After(*run.WaitingSince) {
			out = append(out, e)
		}
	}
	return out
}
