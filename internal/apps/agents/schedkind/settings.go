// Package schedkind is the "schedule" trigger kind: a cron that opens a
// task for an agent, one per period, with no model call. Each binding of
// the kind is backed by a jobs row of type trigger_schedule (the agents
// app owns the runner). This package holds what the kind is: its
// settings, the placeholders a task template may use, and what one firing
// opens.
package schedkind

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
)

// KindName is the kind's registered name.
const KindName = "schedule"

// MaxDueDays bounds the due offset.
const MaxDueDays = 366

// Settings are a schedule binding's settings.
type Settings struct {
	// Cron is a 5-field expression, read in the workspace's timezone.
	Cron string `json:"cron"`
	// Title and Description are the task's text, with period placeholders.
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Priority    string `json:"priority,omitempty"`
	// DueDays: the task is due this many days after the day it opens.
	// Zero means due the day it opens; omit it for no due date.
	DueDays *int `json:"due_days,omitempty"`
}

// SettingsSchema is shown by list_trigger_kinds.
const SettingsSchema = `{
  "type": "object",
  "required": ["cron", "title"],
  "properties": {
    "cron": {"type": "string", "description": "5-field cron in the workspace's timezone, e.g. \"0 8 2 * *\" for 8:00 on the 2nd of each month."},
    "title": {"type": "string", "description": "Task title. Must hold a period placeholder: {year}, {month} (01-12), {month_name}, {quarter} (Q1-Q4) or {date} (YYYY-MM-DD). One task opens per distinct title, so a re-fire or a catch-up after downtime never doubles it."},
    "description": {"type": "string", "description": "Task description; the same placeholders work."},
    "priority": {"type": "string", "description": "blocker, high or normal (default)."},
    "due_days": {"type": "integer", "description": "Due this many days after the task opens (0 = same day). Omit for no due date."}
  }
}`

var placeholderRe = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// placeholders are the period words a template may use, for the instant
// a firing stands for.
var placeholders = map[string]func(t time.Time) string{
	"year":       func(t time.Time) string { return strconv.Itoa(t.Year()) },
	"month":      func(t time.Time) string { return fmt.Sprintf("%02d", int(t.Month())) },
	"month_name": func(t time.Time) string { return t.Month().String() },
	"quarter":    func(t time.Time) string { return fmt.Sprintf("Q%d", (int(t.Month())-1)/3+1) },
	"date":       func(t time.Time) string { return t.Format("2006-01-02") },
}

func placeholderNames() string {
	names := make([]string, 0, len(placeholders))
	for n := range placeholders {
		names = append(names, "{"+n+"}")
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// Parse reads and checks a binding's settings. Its errors say what to fix.
func Parse(raw json.RawMessage) (Settings, error) {
	var s Settings
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("a schedule's settings are cron, title, description, priority and due_days: %w", err)
	}
	s.Cron, s.Title = strings.TrimSpace(s.Cron), strings.TrimSpace(s.Title)
	if s.Cron == "" {
		return s, errors.New("cron is required, e.g. \"0 8 2 * *\" (8:00 on the 2nd of each month)")
	}
	if _, err := models.NextCronRun(s.Cron, "UTC", time.Now()); err != nil {
		return s, fmt.Errorf("cron %q is not a valid 5-field cron expression: %w", s.Cron, errors.Unwrap(err))
	}
	if s.Title == "" {
		return s, errors.New("title is required")
	}
	if !placeholderRe.MatchString(s.Title) {
		return s, fmt.Errorf("the title needs a period placeholder (%s), or every firing would be the same task and only the first would ever open", placeholderNames())
	}
	for _, text := range []string{s.Title, s.Description} {
		for _, m := range placeholderRe.FindAllStringSubmatch(text, -1) {
			if _, ok := placeholders[m[1]]; !ok {
				return s, fmt.Errorf("unknown placeholder {%s}; use %s", m[1], placeholderNames())
			}
		}
	}
	if s.Priority != "" && !task.ValidPriority(s.Priority) {
		return s, fmt.Errorf("priority %q is not one of %s", s.Priority, strings.Join(task.Priorities, ", "))
	}
	if s.DueDays != nil && (*s.DueDays < 0 || *s.DueDays > MaxDueDays) {
		return s, fmt.Errorf("due_days must be between 0 and %d", MaxDueDays)
	}
	return s, nil
}

// Validate is the kind's settings check.
func Validate(raw json.RawMessage) error {
	_, err := Parse(raw)
	return err
}

func fill(text string, at time.Time) string {
	return placeholderRe.ReplaceAllStringFunc(text, func(m string) string {
		if f, ok := placeholders[m[1:len(m)-1]]; ok {
			return f(at)
		}
		return m
	})
}

// Spec is the task one firing opens, for the instant at (in the
// workspace's timezone). The dedup key is the filled-in title: two
// firings that name the same period are the same task, whenever they
// happen, and two periods never collide.
func (s Settings) Spec(at time.Time) agenthooks.TaskSpec {
	title := fill(s.Title, at)
	spec := agenthooks.TaskSpec{
		Title: title, Description: fill(s.Description, at), Priority: s.Priority,
		DedupKey: "schedule:" + title,
	}
	if s.DueDays != nil {
		y, m, d := at.Date()
		due := time.Date(y, m, d+*s.DueDays, 0, 0, 0, 0, time.UTC)
		spec.DueDate = &due
	}
	return spec
}
