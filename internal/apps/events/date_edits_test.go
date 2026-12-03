package events

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func dayList(e *Event) []string {
	loc := e.Loc()
	var out []string
	for _, d := range e.AllDates() {
		out = append(out, d.In(loc).Format("2006-01-02 15:04"))
	}
	return out
}

// Adding a night keeps every date already there, including the past ones a
// listing never shows, and a bare day lands at the series' usual time.
func TestAddDatesKeepsExistingAndUsesUsualTime(t *testing.T) {
	loc := denver(t)
	start := time.Date(2025, 8, 25, 17, 30, 0, 0, loc)
	e := denverEvent(t, start, time.Date(2025, 9, 22, 17, 30, 0, 0, loc))

	err := applyDateEdits(e, UpdateParams{AddDates: []string{"2026-01-19", "2026-02-02 18:00"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"2025-08-25 17:30", "2025-09-22 17:30", "2026-01-19 17:30", "2026-02-02 18:00"}
	if got := dayList(e); !slices.Equal(got, want) {
		t.Fatalf("dates = %v, want %v", got, want)
	}
}

// Removing the first date hands the start to the next one, and the end moves
// with it so the event keeps its length.
func TestRemoveDatesCanDropTheStart(t *testing.T) {
	loc := denver(t)
	start := time.Date(2025, 8, 25, 17, 30, 0, 0, loc)
	e := denverEvent(t, start, time.Date(2025, 9, 22, 17, 30, 0, 0, loc))

	if err := applyDateEdits(e, UpdateParams{RemoveDates: []string{"2025-08-25"}}); err != nil {
		t.Fatal(err)
	}
	if got := dayList(e); !slices.Equal(got, []string{"2025-09-22 17:30"}) {
		t.Fatalf("dates = %v", got)
	}
	if d := e.EndsAt.Sub(e.StartsAt); d != 2*time.Hour {
		t.Errorf("event length changed to %s", d)
	}
}

func TestRemoveDatesRejectsUnknownDayAndEmptying(t *testing.T) {
	loc := denver(t)
	start := time.Date(2025, 8, 25, 17, 30, 0, 0, loc)
	cases := map[string][]string{
		"unknown day": {"2025-08-26"},
		"every date":  {"2025-08-25"},
	}
	for name, remove := range cases {
		e := denverEvent(t, start)
		err := applyDateEdits(e, UpdateParams{RemoveDates: remove})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}

func TestRemoveDatesWontDropARuleAnchor(t *testing.T) {
	loc := denver(t)
	e := denverEvent(t, time.Date(2025, 8, 25, 17, 30, 0, 0, loc))
	e.RRule = "FREQ=WEEKLY;BYDAY=TU"
	err := applyDateEdits(e, UpdateParams{RemoveDates: []string{"2025-08-25"}})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
}
