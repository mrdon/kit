package events

import (
	"slices"
	"strings"
	"time"
)

// Adding and removing single dates.
//
// repeat_dates replaces the whole list, which means a caller adding one night
// to a series has to know every night already in it -- and the event listing
// only shows the dates still ahead, so a caller working from it silently drops
// the past ones. add_dates and remove_dates edit the list in place instead.

// dateOnlyLayout is a bare day, which add_dates reads as "at the usual time".
const dateOnlyLayout = "2006-01-02"

// applyDateEdits applies add_dates and remove_dates. It runs after
// applyRepeatDates, so a caller sending both edits the list they just set.
func applyDateEdits(e *Event, p UpdateParams) error {
	if len(p.AddDates) == 0 && len(p.RemoveDates) == 0 {
		return nil
	}
	if e.AllDay {
		return invalid("all-day events cannot have a list of dates; give the event a start and end time")
	}
	add, err := parseAddedDates(e, p.AddDates)
	if err != nil {
		return err
	}
	all, err := removeDays(e, p.RemoveDates)
	if err != nil {
		return err
	}
	all = append(all, add...)
	if len(all) == 0 {
		return invalid("that removes every date; cancel the event instead")
	}
	setDates(e, all)
	return nil
}

// parseAddedDates reads new dates in the event's zone. A bare day takes the
// series' own start time, because "add the 19th" means the usual slot, not
// midnight.
func parseAddedDates(e *Event, raw []string) ([]time.Time, error) {
	loc := e.Loc()
	start := e.StartsAt.In(loc)
	var out []time.Time
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if day, err := time.ParseInLocation(dateOnlyLayout, s, loc); err == nil {
			out = append(out, time.Date(day.Year(), day.Month(), day.Day(),
				start.Hour(), start.Minute(), 0, 0, loc))
			continue
		}
		t, err := ParseTime(s, loc)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// removeDays returns the event's dates minus those falling on the given days.
// Matching is by calendar day in the event's zone, since that is how people
// name a night. A day the event does not fall on is an error rather than a
// no-op, so a typo cannot look like success.
func removeDays(e *Event, raw []string) ([]time.Time, error) {
	all := e.AllDates()
	if len(raw) == 0 {
		return all, nil
	}
	loc := e.Loc()
	drop := map[string]bool{}
	for _, s := range raw {
		if strings.TrimSpace(s) == "" {
			continue
		}
		t, err := ParseTime(s, loc)
		if err != nil {
			return nil, err
		}
		drop[t.In(loc).Format(dateOnlyLayout)] = true
	}
	if e.RRule != "" && drop[e.StartsAt.In(loc).Format(dateOnlyLayout)] {
		return nil, invalid("the first date anchors the repeat rule; use skip_dates to drop it")
	}
	kept := slices.DeleteFunc(slices.Clone(all), func(d time.Time) bool {
		return drop[d.In(loc).Format(dateOnlyLayout)]
	})
	for day := range drop {
		if !slices.ContainsFunc(all, func(d time.Time) bool { return d.In(loc).Format(dateOnlyLayout) == day }) {
			return nil, invalid("%s is not one of this event's dates", day)
		}
	}
	return kept, nil
}
