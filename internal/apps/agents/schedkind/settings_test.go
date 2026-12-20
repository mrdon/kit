package schedkind

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestParse_Errors(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"no cron":      {`{"title":"T {year}"}`, "cron is required"},
		"bad cron":     {`{"cron":"every day","title":"T {year}"}`, "valid 5-field cron"},
		"no title":     {`{"cron":"0 8 2 * *"}`, "title is required"},
		"no period":    {`{"cron":"0 8 2 * *","title":"Sales tax"}`, "period placeholder"},
		"unknown":      {`{"cron":"0 8 2 * *","title":"Tax {fiscal_year}"}`, "unknown placeholder {fiscal_year}"},
		"unknown desc": {`{"cron":"0 8 2 * *","title":"Tax {year}","description":"{when}"}`, "unknown placeholder {when}"},
		"priority":     {`{"cron":"0 8 2 * *","title":"Tax {year}","priority":"urgent"}`, "priority"},
		"due":          {`{"cron":"0 8 2 * *","title":"Tax {year}","due_days":-1}`, "due_days"},
		"typo":         {`{"cron":"0 8 2 * *","title":"Tax {year}","due_in":3}`, "due_in"},
		"not object":   {`[1]`, "settings are"},
	} {
		_, err := Parse(json.RawMessage(tc.in))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
	}
}

func TestSpec_PlaceholdersAndDue(t *testing.T) {
	s, err := Parse(json.RawMessage(`{"cron":"0 8 2 * *","title":"Colorado sales tax: {month_name} {year}",
		"description":"{quarter} {month} filed on {date}","priority":"high","due_days":18}`))
	if err != nil {
		t.Fatal(err)
	}
	denver, _ := time.LoadLocation("America/Denver")
	spec := s.Spec(time.Date(2026, 3, 2, 8, 0, 0, 0, denver))
	if spec.Title != "Colorado sales tax: March 2026" || spec.Description != "Q1 03 filed on 2026-03-02" {
		t.Errorf("title %q description %q", spec.Title, spec.Description)
	}
	if spec.DueDate == nil || spec.DueDate.Format("2006-01-02") != "2026-03-20" || spec.Priority != "high" {
		t.Errorf("due %v priority %q, want the 20th and high", spec.DueDate, spec.Priority)
	}
	if spec.DedupKey != "schedule:Colorado sales tax: March 2026" {
		t.Errorf("dedup key %q", spec.DedupKey)
	}
	// The due offset rolls over the month end.
	s.DueDays = new(int)
	*s.DueDays = 30
	if d := s.Spec(time.Date(2026, 12, 2, 8, 0, 0, 0, denver)).DueDate; d.Format("2006-01-02") != "2027-01-01" {
		t.Errorf("due = %v", d)
	}
	s.DueDays = nil
	if s.Spec(time.Now()).DueDate != nil {
		t.Error("no due_days means no due date")
	}
}
