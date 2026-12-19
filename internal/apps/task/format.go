package task

// Text rendering of tasks for the agent and MCP surfaces.

import (
	"fmt"
	"strings"
	"time"
)

// FormatTask formats a task for display.
func FormatTask(t *Task) string {
	return formatTaskLine(t, true)
}

func formatTaskLine(t *Task, truncateDesc bool) string {
	var status string
	switch t.Status {
	case "open":
		status = "Open"
	case "in_progress":
		status = "In Progress"
	case "blocked":
		status = "Blocked"
	case "done":
		status = "Done"
	case "cancelled":
		status = "Cancelled"
	default:
		status = t.Status
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[%s] %s — %s (priority: %s)", t.ID, t.Title, status, t.Priority)

	if t.AssigneeUserID == nil {
		b.WriteString(" [unassigned]")
	}
	if t.DueDate != nil {
		fmt.Fprintf(&b, " [due: %s]", t.DueDate.Format("2006-01-02"))
	}
	if t.BlockedReason != "" {
		b.WriteString("\n  Blocked: ")
		b.WriteString(t.BlockedReason)
	}
	if t.Description != "" {
		desc := t.Description
		if truncateDesc && len(desc) > 100 {
			desc = desc[:100] + "..."
		}
		b.WriteString("\n  ")
		b.WriteString(desc)
	}
	return b.String()
}

// FormatTaskDetailed formats a task with its events for display.
func FormatTaskDetailed(t *Task, events []TaskEvent) string {
	var b strings.Builder
	b.WriteString(formatTaskLine(t, false))
	if t.ClosedAt != nil {
		b.WriteString("\n  Closed: ")
		b.WriteString(t.ClosedAt.Format(time.RFC3339))
	}
	if len(events) > 0 {
		b.WriteString("\n\nRecent activity:")
		for _, e := range events {
			ts := e.CreatedAt.Format("2006-01-02 15:04")
			switch e.EventType {
			case "comment":
				fmt.Fprintf(&b, "\n  [%s] %s", ts, e.Content)
			case "status_change":
				fmt.Fprintf(&b, "\n  [%s] Status: %s → %s", ts, e.OldValue, e.NewValue)
				if e.Content != "" {
					fmt.Fprintf(&b, " (%s)", e.Content)
				}
			case "assignment":
				fmt.Fprintf(&b, "\n  [%s] Re-scoped: %s → %s", ts, e.OldValue, e.NewValue)
			case "assignee_change":
				fmt.Fprintf(&b, "\n  [%s] Assignee: %s → %s", ts, e.OldValue, e.NewValue)
			case "priority_change":
				fmt.Fprintf(&b, "\n  [%s] Priority: %s → %s", ts, e.OldValue, e.NewValue)
			}
		}
	}
	return b.String()
}
