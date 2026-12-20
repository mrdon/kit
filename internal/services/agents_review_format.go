package services

// Plain data and text rendering for reviewing a named agent: its
// configuration history and what its runs led to. Shared by the agent and
// MCP tool surfaces and the console API, so all three say the same thing.

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AgentConfig is an agent's whole configuration at one moment. It is what
// a version row stores, so the JSON names are a storage format.
type AgentConfig struct {
	Name           string                `json:"name"`
	Charter        string                `json:"charter"`
	Model          string                `json:"model"`
	IconEmoji      string                `json:"icon_emoji"`
	HomeChannel    string                `json:"home_channel"`
	Enabled        bool                  `json:"enabled"`
	MaxTurnsPerRun int                   `json:"max_turns_per_run"`
	MaxRunsPerTask int                   `json:"max_runs_per_task"`
	DailyBudgetUSD float64               `json:"daily_budget_usd"`
	Roles          []string              `json:"roles"`
	Tools          []string              `json:"tools"`
	Schedules      []AgentConfigSchedule `json:"schedules"`
}

// AgentConfigSchedule is one schedule inside an AgentConfig.
type AgentConfigSchedule struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	CronExpr     string `json:"cron_expr"`
	Instructions string `json:"instructions"`
	Subjects     string `json:"subjects"`
	Paused       bool   `json:"paused"`
}

// ConfigChange is one field that differs between two configurations.
// Lines is set for the charter, whose change is shown line by line.
type ConfigChange struct {
	Field  string     `json:"field"`
	Label  string     `json:"label"`
	Before string     `json:"before"`
	After  string     `json:"after"`
	Lines  []DiffLine `json:"lines,omitempty"`
}

// DiffLine is one line of a line diff: Op is " ", "+" or "-".
type DiffLine struct {
	Op   string `json:"op"`
	Text string `json:"text"`
}

// DiffAgentConfig lists what changed from before to after, in a fixed
// order. Two equal configurations give nil.
func DiffAgentConfig(before, after AgentConfig) []ConfigChange {
	var out []ConfigChange
	add := func(field, label, b, a string) {
		if b != a {
			out = append(out, ConfigChange{Field: field, Label: label, Before: b, After: a})
		}
	}
	add("name", "Name", before.Name, after.Name)
	if before.Charter != after.Charter {
		out = append(out, ConfigChange{
			Field: "charter", Label: "Charter", Before: before.Charter, After: after.Charter,
			Lines: LineDiff(before.Charter, after.Charter),
		})
	}
	add("model", "Model", before.Model, after.Model)
	add("icon_emoji", "Icon", before.IconEmoji, after.IconEmoji)
	add("home_channel", "Home channel", before.HomeChannel, after.HomeChannel)
	add("enabled", "Enabled", onOff(before.Enabled), onOff(after.Enabled))
	add("max_turns_per_run", "Turns per run", strconv.Itoa(before.MaxTurnsPerRun), strconv.Itoa(after.MaxTurnsPerRun))
	add("max_runs_per_task", "Runs per task", strconv.Itoa(before.MaxRunsPerTask), strconv.Itoa(after.MaxRunsPerTask))
	add("daily_budget_usd", "Daily budget", fmt.Sprintf("$%.2f", before.DailyBudgetUSD), fmt.Sprintf("$%.2f", after.DailyBudgetUSD))
	add("roles", "Roles", strings.Join(before.Roles, ", "), strings.Join(after.Roles, ", "))
	add("tools", "Tools", strings.Join(before.Tools, ", "), strings.Join(after.Tools, ", "))
	return append(out, diffSchedules(before.Schedules, after.Schedules)...)
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func scheduleText(s AgentConfigSchedule) string {
	out := fmt.Sprintf("%s: cron %s", s.Name, s.CronExpr)
	if s.Subjects != "" {
		out += ", one run per person in " + s.Subjects
	}
	if s.Paused {
		out += ", paused"
	}
	return out + "\n" + s.Instructions
}

func diffSchedules(before, after []AgentConfigSchedule) []ConfigChange {
	var out []ConfigChange
	was := map[string]AgentConfigSchedule{}
	for _, s := range before {
		was[s.ID] = s
	}
	seen := map[string]bool{}
	for _, s := range after {
		seen[s.ID] = true
		old, ok := was[s.ID]
		switch {
		case !ok:
			out = append(out, ConfigChange{Field: "schedule", Label: "Schedule added", After: scheduleText(s)})
		case old != s:
			out = append(out, ConfigChange{Field: "schedule", Label: "Schedule changed", Before: scheduleText(old), After: scheduleText(s)})
		}
	}
	for _, s := range before {
		if !seen[s.ID] {
			out = append(out, ConfigChange{Field: "schedule", Label: "Schedule removed", Before: scheduleText(s)})
		}
	}
	return out
}

// SummarizeConfigChanges is one line naming what changed, for a history
// list: short values are shown, the charter is only named.
func SummarizeConfigChanges(changes []ConfigChange) string {
	if len(changes) == 0 {
		return "no change"
	}
	parts := make([]string, 0, len(changes))
	for _, c := range changes {
		switch c.Field {
		case "charter":
			parts = append(parts, "charter edited")
		case "schedule":
			parts = append(parts, strings.ToLower(c.Label))
		case "tools", "roles":
			parts = append(parts, strings.ToLower(c.Label)+" "+listDelta(c.Before, c.After))
		default:
			parts = append(parts, fmt.Sprintf("%s %s → %s", strings.ToLower(c.Label), orNone(c.Before), orNone(c.After)))
		}
	}
	return strings.Join(parts, "; ")
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// listDelta renders the difference of two comma lists as "+a −b".
func listDelta(before, after string) string {
	split := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(s, ", ")
	}
	b, a := split(before), split(after)
	var parts []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			parts = append(parts, "+"+x)
		}
	}
	for _, x := range b {
		if !slices.Contains(a, x) {
			parts = append(parts, "−"+x)
		}
	}
	return strings.Join(parts, " ")
}

// lineDiffMax bounds the lines compared: a charter is capped well below
// this, and the table the diff builds is quadratic.
const lineDiffMax = 2000

// LineDiff is a line-by-line diff of two texts (longest common
// subsequence). Texts too long to compare come back as all-removed then
// all-added.
func LineDiff(before, after string) []DiffLine {
	a, b := splitLines(before), splitLines(after)
	if len(a) > lineDiffMax || len(b) > lineDiffMax {
		out := make([]DiffLine, 0, len(a)+len(b))
		for _, l := range a {
			out = append(out, DiffLine{Op: "-", Text: l})
		}
		for _, l := range b {
			out = append(out, DiffLine{Op: "+", Text: l})
		}
		return out
	}
	// lcs[i][j] is the length of the common subsequence of a[i:] and b[j:].
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	out := make([]DiffLine, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			out = append(out, DiffLine{Op: " ", Text: a[i]})
			i, j = i+1, j+1
		case lcs[i+1][j] >= lcs[i][j+1]:
			out = append(out, DiffLine{Op: "-", Text: a[i]})
			i++
		default:
			out = append(out, DiffLine{Op: "+", Text: b[j]})
			j++
		}
	}
	for ; i < len(a); i++ {
		out = append(out, DiffLine{Op: "-", Text: a[i]})
	}
	for ; j < len(b); j++ {
		out = append(out, DiffLine{Op: "+", Text: b[j]})
	}
	return out
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
}

// AgentVersionView is one configuration version as the tools show it.
type AgentVersionView struct {
	Version      int
	At           time.Time
	By           string
	Source       string
	Note         string
	Summary      string
	RestoredFrom int
}

func versionLine(v AgentVersionView) string {
	line := fmt.Sprintf("v%d  %s  %s", v.Version, v.At.UTC().Format("2006-01-02 15:04"), v.Summary)
	if v.By != "" {
		line += "  (by " + v.By
		if v.Source != "" {
			line += ", " + v.Source
		}
		line += ")"
	} else if v.Source != "" {
		line += "  (" + v.Source + ")"
	}
	if v.Note != "" {
		line += "\n      note: " + v.Note
	}
	return line
}

// FormatConfigHistory lists an agent's versions, newest first.
func FormatConfigHistory(agent string, versions []AgentVersionView) string {
	if len(versions) == 0 {
		return agent + " has no configuration history yet."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Configuration history of %s, newest first (times UTC):\n", agent)
	for _, v := range versions {
		b.WriteString(versionLine(v))
		b.WriteByte('\n')
	}
	b.WriteString("\nget_config_history with a version shows exactly what changed. restore_agent_config puts an old version back as a new one.")
	return b.String()
}

// FormatConfigVersion shows one version: what changed from the one before
// it, the charter line by line, and the configuration it left.
func FormatConfigVersion(agent string, v AgentVersionView, cfg AgentConfig, changes []ConfigChange) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s, %s\n", agent, versionLine(v))
	if v.Version == 1 {
		b.WriteString("\nThis is the first version on record.\n")
	} else if len(changes) == 0 {
		b.WriteString("\nNothing differs from the version before.\n")
	} else {
		b.WriteString("\nChanged from the version before:\n")
		for _, c := range changes {
			if c.Field == "charter" {
				b.WriteString("- Charter:\n")
				for _, l := range c.Lines {
					if l.Op != " " {
						fmt.Fprintf(&b, "    %s %s\n", l.Op, l.Text)
					}
				}
				continue
			}
			fmt.Fprintf(&b, "- %s: %s → %s\n", c.Label, orNone(c.Before), orNone(c.After))
		}
	}
	fmt.Fprintf(&b, "\nConfiguration at v%d:\n", v.Version)
	fmt.Fprintf(&b, "Model: %s\nEnabled: %s\nLimits: %d turns per run, %d runs per task, $%.2f per day\n",
		cfg.Model, onOff(cfg.Enabled), cfg.MaxTurnsPerRun, cfg.MaxRunsPerTask, cfg.DailyBudgetUSD)
	fmt.Fprintf(&b, "Roles: %s\nTools: %s\n", orNone(strings.Join(cfg.Roles, ", ")), orNone(strings.Join(cfg.Tools, ", ")))
	for _, s := range cfg.Schedules {
		fmt.Fprintf(&b, "Schedule: %s\n", strings.ReplaceAll(scheduleText(s), "\n", " | "))
	}
	b.WriteString("\nCharter:\n" + orNone(cfg.Charter))
	return b.String()
}
