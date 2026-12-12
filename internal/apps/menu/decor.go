package menu

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Seasonal decoration along the top edge of the wall.
//
// One setting per workspace: follow the calendar, off, or one theme forced on.
// The server works out which theme is showing and puts it in the board's
// version stamp, so a screen on the wall changes over by itself at midnight
// on the first day of a window, and within a poll of a bartender flipping it.

// Decoration modes besides a theme's key.
const (
	DecorAuto = "auto"
	DecorOff  = "off"
)

// decorTheme is one decoration and the days it shows when following the
// calendar.
type decorTheme struct {
	Key   string
	Label string
	// window returns the first and last day it shows in a given year, as
	// dates in the venue's timezone. A window that crosses New Year (the
	// winter lights) is the one that starts in that year.
	window func(year int) (time.Time, time.Time)
	style  decorStyle
}

// decorThemes in calendar order. When two windows touch, the first one listed
// wins: St. Patrick's over an early Easter, Thanksgiving weekend over the
// first of December.
var decorThemes = []decorTheme{
	{Key: "valentines", Label: "Valentine's Day hearts", window: fixedWindow(time.February, 7, time.February, 14), style: heartStyle},
	{Key: "st-patricks", Label: "St. Patrick's Day shamrocks", window: fixedWindow(time.March, 10, time.March, 17), style: shamrockStyle},
	{Key: "easter", Label: "Easter eggs", window: easterWindow, style: eggStyle},
	{Key: "memorial-day", Label: "Memorial Day bunting", window: mondayWeekend(time.May, -1), style: flagBunting},
	{Key: "fourth-of-july", Label: "Fourth of July stars", window: fixedWindow(time.June, 28, time.July, 5), style: starStyle},
	{Key: "labor-day", Label: "Labor Day bunting", window: mondayWeekend(time.September, 1), style: flagBunting},
	{Key: "oktoberfest", Label: "Oktoberfest bunting", window: oktoberfestWindow, style: bavarianBunting},
	{Key: "halloween", Label: "Halloween lights", window: fixedWindow(time.October, 24, time.October, 31), style: halloweenStyle},
	{Key: "thanksgiving", Label: "Thanksgiving leaves", window: thanksgivingWindow, style: leafStyle},
	{Key: "winter", Label: "Winter holiday lights", window: fixedWindow(time.December, 1, time.January, 2), style: winterStyle},
}

func decorThemeByKey(key string) (decorTheme, bool) {
	for _, t := range decorThemes {
		if t.Key == key {
			return t, true
		}
	}
	return decorTheme{}, false
}

func validDecorMode(mode string) bool {
	if mode == DecorAuto || mode == DecorOff {
		return true
	}
	_, ok := decorThemeByKey(mode)
	return ok
}

// activeDecor is the theme showing at now under mode, or "" for none.
func activeDecor(mode string, now time.Time, loc *time.Location) string {
	switch mode {
	case DecorOff:
		return ""
	case DecorAuto, "":
		if t, ok := themeOn(now.In(loc)); ok {
			return t.Key
		}
		return ""
	}
	if _, ok := decorThemeByKey(mode); ok {
		return mode
	}
	return ""
}

// themeOn finds the theme whose window holds day, checking this year's
// windows and last year's (for one that runs over New Year).
func themeOn(now time.Time) (decorTheme, bool) {
	day := dateOf(now)
	for _, t := range decorThemes {
		for _, y := range []int{day.Year(), day.Year() - 1} {
			from, to := t.window(y)
			if !day.Before(from) && !day.After(to) {
				return t, true
			}
		}
	}
	return decorTheme{}, false
}

// nextWindow is the theme's window that is current or next, for showing when
// it will be on.
func (t decorTheme) nextWindow(now time.Time) (time.Time, time.Time) {
	day := dateOf(now)
	for _, y := range []int{day.Year() - 1, day.Year(), day.Year() + 1} {
		if from, to := t.window(y); !to.Before(day) {
			return from, to
		}
	}
	return t.window(day.Year() + 1)
}

// whenText reads a window as "Feb 7 to 14" or "Dec 1 to Jan 2".
func whenText(from, to time.Time) string {
	if from.Month() == to.Month() {
		return fmt.Sprintf("%s %d to %d", from.Format("Jan"), from.Day(), to.Day())
	}
	return fmt.Sprintf("%s %d to %s %d", from.Format("Jan"), from.Day(), to.Format("Jan"), to.Day())
}

// dateOf drops the clock, keeping the calendar day as the venue sees it.
func dateOf(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func ymd(year int, m time.Month, d int) time.Time {
	return time.Date(year, m, d, 0, 0, 0, 0, time.UTC)
}

func fixedWindow(m1 time.Month, d1 int, m2 time.Month, d2 int) func(int) (time.Time, time.Time) {
	return func(year int) (time.Time, time.Time) {
		to := ymd(year, m2, d2)
		if m2 < m1 {
			to = ymd(year+1, m2, d2)
		}
		return ymd(year, m1, d1), to
	}
}

// nthWeekday is the nth wd of the month; n of -1 is the last one.
func nthWeekday(year int, m time.Month, wd time.Weekday, n int) time.Time {
	if n < 0 {
		last := ymd(year, m+1, 1).AddDate(0, 0, -1)
		return last.AddDate(0, 0, -((int(last.Weekday()) - int(wd) + 7) % 7))
	}
	first := ymd(year, m, 1)
	return first.AddDate(0, 0, (int(wd)-int(first.Weekday())+7)%7+7*(n-1))
}

// mondayWeekend is the long weekend of a Monday holiday, Friday to Monday.
func mondayWeekend(m time.Month, n int) func(int) (time.Time, time.Time) {
	return func(year int) (time.Time, time.Time) {
		mon := nthWeekday(year, m, time.Monday, n)
		return mon.AddDate(0, 0, -3), mon
	}
}

// thanksgivingWindow runs from the Friday before to the Sunday after.
func thanksgivingWindow(year int) (time.Time, time.Time) {
	thu := nthWeekday(year, time.November, time.Thursday, 4)
	return thu.AddDate(0, 0, -6), thu.AddDate(0, 0, 3)
}

// oktoberfestWindow follows Munich's: it ends on the first Sunday of October,
// or on 3 October when that comes later, and opens on the Saturday sixteen
// days before.
func oktoberfestWindow(year int) (time.Time, time.Time) {
	end := nthWeekday(year, time.October, time.Sunday, 1)
	if end.Day() < 3 {
		end = ymd(year, time.October, 3)
	}
	start := end.AddDate(0, 0, -15)
	start = start.AddDate(0, 0, -((int(start.Weekday()) - int(time.Saturday) + 7) % 7))
	return start, end
}

// easterWindow is the week up to Easter Sunday.
func easterWindow(year int) (time.Time, time.Time) {
	e := easterSunday(year)
	return e.AddDate(0, 0, -7), e
}

// easterSunday is the Western date, by the anonymous Gregorian algorithm.
func easterSunday(year int) time.Time {
	a := year % 19
	b, c := year/100, year%100
	d, e := b/4, b%4
	f := (b + 8) / 25
	g := (b - f + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i, k := c/4, c%4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	month := (h + l - 7*m + 114) / 31
	day := (h+l-7*m+114)%31 + 1
	return ymd(year, time.Month(month), day)
}

// decorVersion puts the showing theme in front of the wall's version, so a
// screen reloads when it changes. Nothing showing adds nothing, which keeps a
// workspace that never decorates on the stamp it had.
func decorVersion(key, v string) string {
	if key == "" {
		return v
	}
	return "d" + key + "." + v
}

// LoadDecor reads the workspace's mode. None stored is auto.
func LoadDecor(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (string, error) {
	const q = `SELECT mode FROM app_menu_decor WHERE tenant_id = $1`
	var mode string
	err := pool.QueryRow(ctx, q, tenantID).Scan(&mode)
	if errors.Is(err, pgx.ErrNoRows) {
		return DecorAuto, nil
	}
	if err != nil {
		return "", fmt.Errorf("loading menu decoration: %w", err)
	}
	return mode, nil
}

// SaveDecor stores the workspace's mode.
func SaveDecor(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, mode string) error {
	if !validDecorMode(mode) {
		return fmt.Errorf("%w: unknown decoration %q", ErrPayloadInvalid, mode)
	}
	const q = `INSERT INTO app_menu_decor (tenant_id, mode)
	           VALUES ($1, $2)
	           ON CONFLICT (tenant_id) DO UPDATE
	             SET mode = EXCLUDED.mode, updated_at = NOW()`
	if _, err := pool.Exec(ctx, q, tenantID, mode); err != nil {
		return fmt.Errorf("saving menu decoration: %w", err)
	}
	return nil
}

// decorFor is the theme showing now for a workspace. A load that fails shows
// nothing rather than failing the board: it is decoration.
func (a *App) decorFor(ctx context.Context, tenantID uuid.UUID, loc *time.Location) string {
	mode, err := LoadDecor(ctx, a.pool, tenantID)
	if err != nil {
		mode = DecorOff
	}
	return activeDecor(mode, timeNow(), loc)
}
