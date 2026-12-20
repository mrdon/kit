package services

// Text rendering for named agents and their runs, shared by the agent and
// MCP tool surfaces so both say the same thing. The view structs are
// plain data: the agents app (which imports this package, not the other
// way round) fills them in.

import (
	"fmt"
	"strings"
	"time"
)

// AgentView is a named agent as the admin tools show it.
type AgentView struct {
	ID          string
	Name        string
	Description string
	Model       string
	IconEmoji   string
	// HomeChannel is the Slack channel it may post in outside the thread
	// a task was asked in; empty for none.
	HomeChannel    string
	Enabled        bool
	MaxTurnsPerRun int
	MaxRunsPerTask int
	DailyBudgetUSD float64
	// Roles are the roles it was explicitly given.
	Roles []string
	// Tools are its granted tools; NeedsApproval is the subset whose calls
	// file an approval card.
	Tools         []string
	NeedsApproval []string
}

// AgentRunView is one run as the admin tools show it.
type AgentRunView struct {
	ID        string
	AgentName string
	TaskID    string
	Trigger   string
	Status    string
	Model     string
	CostUSD   float64
	TokensIn  int64
	TokensOut int64
	// TokensCacheRead and TokensCacheWrite are the input tokens read from
	// and written to the prompt cache. They are billed, and are not part
	// of TokensIn.
	TokensCacheRead  int64
	TokensCacheWrite int64
	Summary          string
	Error            string
	CreatedAt        time.Time
	Finished         *time.Time
	// Subject is the person the run was about, when it had one.
	Subject string
	// SummaryWithheld is set when the run was about a person and the
	// reader is someone else: the summary is that person's.
	SummaryWithheld bool
}

// FormatAgentLine renders one agent on a line, for lists.
func FormatAgentLine(a AgentView) string {
	state := ""
	if !a.Enabled {
		state = " (disabled)"
	}
	roles := "no roles"
	if len(a.Roles) > 0 {
		roles = "roles: " + strings.Join(a.Roles, ", ")
	}
	return fmt.Sprintf("%s%s — %s; %d tools; %s; uuid:%s",
		a.Name, state, roles, len(a.Tools), a.Model, a.ID)
}

// FormatAgentList renders every agent, or says there are none.
func FormatAgentList(agents []AgentView) string {
	if len(agents) == 0 {
		return "No agents yet. Create one with create_agent."
	}
	var b strings.Builder
	for _, a := range agents {
		b.WriteString(FormatAgentLine(a))
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatAgentDetail renders one agent in full.
func FormatAgentDetail(a AgentView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (agent, uuid:%s)\n", a.Name, a.ID)
	if a.Enabled {
		b.WriteString("Status: enabled\n")
	} else {
		b.WriteString("Status: disabled\n")
	}
	fmt.Fprintf(&b, "Model: %s\n", a.Model)
	if a.IconEmoji != "" {
		fmt.Fprintf(&b, "Icon: %s\n", a.IconEmoji)
	}
	if a.HomeChannel != "" {
		fmt.Fprintf(&b, "Home channel: %s (where it posts when a task was not asked for in a Slack thread)\n", a.HomeChannel)
	} else {
		b.WriteString("Home channel: none (it posts in Slack only in the thread a task was asked in)\n")
	}
	fmt.Fprintf(&b, "Limits: %d turns per run, %d runs per task, $%.2f per day\n",
		a.MaxTurnsPerRun, a.MaxRunsPerTask, a.DailyBudgetUSD)
	if len(a.Roles) == 0 {
		b.WriteString("Roles: none yet, so it can't be given any task outside the member role. Set them with set_agent_roles.\n")
	} else {
		fmt.Fprintf(&b, "Roles: %s (plus member, which everyone has)\n", strings.Join(a.Roles, ", "))
	}
	if len(a.Tools) == 0 {
		b.WriteString("Tools: none granted. Grant them with grant_agent_tool.\n")
	} else {
		fmt.Fprintf(&b, "Tools: %s\n", strings.Join(a.Tools, ", "))
	}
	if len(a.NeedsApproval) > 0 {
		fmt.Fprintf(&b, "Needs approval on every call: %s\n", strings.Join(a.NeedsApproval, ", "))
	}
	b.WriteString("\nCharter:\n")
	if a.Description == "" {
		b.WriteString("(none)")
	} else {
		b.WriteString(a.Description)
	}
	return b.String()
}

// FormatAgentRunLine renders one run on a line, for lists.
func FormatAgentRunLine(r AgentRunView) string {
	line := fmt.Sprintf("[%s] %s — %s (%s) $%.4f run:%s",
		r.CreatedAt.UTC().Format("2006-01-02 15:04"), r.AgentName, r.Status, r.Trigger, r.CostUSD, r.ID)
	if r.TaskID != "" {
		line += " task:" + r.TaskID
	}
	if r.Subject != "" {
		line += " for:" + r.Subject
	}
	if r.Error != "" {
		line += " — " + r.Error
	}
	return line
}

// FormatAgentRunList renders runs newest first, or says there are none.
func FormatAgentRunList(runs []AgentRunView) string {
	if len(runs) == 0 {
		return "No agent runs yet."
	}
	var b strings.Builder
	for _, r := range runs {
		b.WriteString(FormatAgentRunLine(r))
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatAgentRunDetail renders one run with its transcript. transcript is
// the output of FormatSessionEvents, or "" once it has been pruned.
func FormatAgentRunDetail(r AgentRunView, transcript string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Run %s\nAgent: %s\nStatus: %s\nTrigger: %s\nModel: %s\n",
		r.ID, r.AgentName, r.Status, r.Trigger, r.Model)
	if r.TaskID != "" {
		fmt.Fprintf(&b, "Task: %s\n", r.TaskID)
	}
	if r.Subject != "" {
		fmt.Fprintf(&b, "About: %s\n", r.Subject)
	}
	fmt.Fprintf(&b, "Started: %s\n", r.CreatedAt.UTC().Format(time.RFC3339))
	if r.Finished != nil {
		fmt.Fprintf(&b, "Finished: %s\n", r.Finished.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "Cost: $%.4f (%s)\n", r.CostUSD, FormatRunTokens(r))
	if r.Summary != "" {
		fmt.Fprintf(&b, "\nSummary:\n%s\n", r.Summary)
	} else if r.SummaryWithheld {
		fmt.Fprintf(&b, "\nSummary: (withheld: the run was about %s; only they can read what it wrote)\n", r.Subject)
	}
	if r.Error != "" {
		fmt.Fprintf(&b, "\nError: %s\n", r.Error)
	}
	b.WriteString("\nTranscript:\n")
	if strings.TrimSpace(transcript) == "" {
		b.WriteString("(none: the run made no model calls, or its transcript has been pruned)")
	} else {
		b.WriteString(transcript)
	}
	return b.String()
}

// FormatRunTokens is a run's token line. Cached input is most of what a
// multi-turn run reads, so leaving it out made the count look nothing
// like the cost beside it.
func FormatRunTokens(r AgentRunView) string {
	return fmt.Sprintf("%d tokens in, %d out; cached input: %d read, %d written",
		r.TokensIn, r.TokensOut, r.TokensCacheRead, r.TokensCacheWrite)
}

// FormatGrantableTools renders the tool picker: every tool an agent can be
// granted, grouped by where its effect lands. byEffect maps an effect to
// its tool names, already sorted.
func FormatGrantableTools(byEffect map[ToolEffect][]string) string {
	var b strings.Builder
	sections := []struct {
		effect ToolEffect
		title  string
	}{
		{EffectRead, "Read only"},
		{EffectInternal, "Writes inside Kit (no approval)"},
		{EffectExternal, "Leaves Kit (asks for approval on every call)"},
	}
	for _, s := range sections {
		if len(byEffect[s.effect]) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\n", s.title, strings.Join(byEffect[s.effect], ", "))
	}
	return strings.TrimRight(b.String(), "\n")
}

// AgentRosterEntry is an agent as someone who may hand it work sees it:
// its name and one line about what it is for. Nothing an admin configured
// beyond that.
type AgentRosterEntry struct {
	Name  string
	About string
}

// FormatAgentRoster renders the agents a caller may hand work to, one per
// line.
func FormatAgentRoster(agents []AgentRosterEntry) string {
	var b strings.Builder
	for _, a := range agents {
		b.WriteString("- " + a.Name)
		if a.About != "" {
			b.WriteString(": " + a.About)
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatAgentRosterList is list_agents for someone who is not an admin.
func FormatAgentRosterList(agents []AgentRosterEntry) string {
	if len(agents) == 0 {
		return "There are no agents you can hand work to. An agent takes work from admins and from people who share one of its roles."
	}
	return "Agents you can hand work to (handoff, or create_task with assignee set to the agent's name, in a role you share with it):\n" +
		FormatAgentRoster(agents)
}

// HandoffView is the result of a handoff, for both tool surfaces.
type HandoffView struct {
	Agent string
	Role  string
	Tasks []HandoffTaskView
	// InThread is true when the agent will reply in the Slack thread the
	// request came from.
	InThread bool
}

// HandoffTaskView is one task a handoff created.
type HandoffTaskView struct {
	ID    string
	Title string
}

// FormatHandoff says what a handoff created and what happens next.
func FormatHandoff(h HandoffView) string {
	var b strings.Builder
	noun := "tasks"
	if len(h.Tasks) == 1 {
		noun = "task"
	}
	fmt.Fprintf(&b, "Handed %d %s to %s in the %s role:\n", len(h.Tasks), noun, h.Agent, h.Role)
	for _, t := range h.Tasks {
		fmt.Fprintf(&b, "- [%s] %s\n", t.ID, t.Title)
	}
	if len(h.Tasks) > 1 {
		fmt.Fprintf(&b, "%s works them side by side", h.Agent)
	} else {
		fmt.Fprintf(&b, "%s has started on it", h.Agent)
	}
	if h.InThread {
		b.WriteString(" and replies in this thread itself. Don't repeat its work or promise a result; a short acknowledgement is enough.")
	} else {
		b.WriteString(". What it does shows up as comments on each task.")
	}
	return b.String()
}
