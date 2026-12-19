package task

// Snoozing: hiding a task from the swipe feed until a later day. Split out
// of service.go, which holds create, update and the access checks.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// snoozeHourLocal is the clock hour (local to the tenant's timezone) a
// snoozed task reappears at. 03:00 keeps the task off the feed through
// the overnight window regardless of how late the user is working;
// anything on the snoozer's desk for the next morning shows up before
// they wake up, not in the middle of the night.
const snoozeHourLocal = 3

// snoozeMonthHourLocal is the wake hour for the "1 month" option. We use
// 07:00 (not 03:00) because a month-out snooze is closer to "I'll think
// about this next month" than "wake me before the workday" — landing at
// the start of business is the right rhythm for that intent.
const snoozeMonthHourLocal = 7

// SnoozeDaysToUntil validates a snooze duration (between 1 and 365 days)
// and returns the snoozed_until timestamp: N calendar days from today
// (in tz), clock set to snoozeHourLocal local, converted to UTC. Shared
// by the card action handler, agent tool, and MCP tool so the bounds
// and time calculation live in one place. The UI exposes a curated set
// of options; this validator only catches typos and abuse.
func SnoozeDaysToUntil(days int, tz string) (time.Time, error) {
	if days < 1 || days > 365 {
		return time.Time{}, fmt.Errorf("snooze days must be between 1 and 365 (got %d)", days)
	}
	return snoozeUntilAt(time.Now(), days, tz)
}

// snoozeUntilAt is the pure computation behind SnoozeDaysToUntil,
// exposed to the test package so the "advance N days then set to
// 03:00 local" rule can be verified without freezing wall time.
func snoozeUntilAt(now time.Time, days int, tz string) (time.Time, error) {
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.Time{}, fmt.Errorf("loading timezone %q: %w", tz, err)
	}
	local := now.In(loc)
	advanced := time.Date(local.Year(), local.Month(), local.Day()+days,
		snoozeHourLocal, 0, 0, 0, loc)
	return advanced.UTC(), nil
}

// SnoozeDays looks up the tenant timezone and snoozes the task until
// snoozeHourLocal (03:00) local time N days from today. Thin wrapper
// around Snooze so callers don't have to fetch the tenant row
// themselves.
func (s *TaskService) SnoozeDays(ctx context.Context, c *services.Caller, taskID uuid.UUID, days int) (*Task, error) {
	tz, err := s.tenantTimezone(ctx, c.TenantID)
	if err != nil {
		return nil, err
	}
	until, err := SnoozeDaysToUntil(days, tz)
	if err != nil {
		return nil, err
	}
	return s.Snooze(ctx, c, taskID, until)
}

// SnoozeUntilNextMonday snoozes the task until the upcoming Monday at
// snoozeHourLocal (03:00) in the tenant timezone. If today is Monday,
// "next" means a full week out — the user tapped "Monday" knowing today
// is Monday, so they mean the one after this.
func (s *TaskService) SnoozeUntilNextMonday(ctx context.Context, c *services.Caller, taskID uuid.UUID) (*Task, error) {
	tz, err := s.tenantTimezone(ctx, c.TenantID)
	if err != nil {
		return nil, err
	}
	until, err := snoozeUntilNextMondayAt(time.Now(), tz)
	if err != nil {
		return nil, err
	}
	return s.Snooze(ctx, c, taskID, until)
}

func (s *TaskService) tenantTimezone(ctx context.Context, tenantID uuid.UUID) (string, error) {
	tenant, err := models.GetTenantByID(ctx, s.pool, tenantID)
	if err != nil {
		return "", fmt.Errorf("looking up tenant: %w", err)
	}
	if tenant == nil || tenant.Timezone == "" {
		return "UTC", nil
	}
	return tenant.Timezone, nil
}

// SnoozeOneMonth snoozes the task until 30 calendar days from now,
// snapped forward to the first Monday at or after that date, at
// snoozeMonthHourLocal (07:00) in the tenant timezone. The "month then
// Monday" rhythm matches the cards-side action so all surfaces wake on
// the same beat.
func (s *TaskService) SnoozeOneMonth(ctx context.Context, c *services.Caller, taskID uuid.UUID) (*Task, error) {
	tz, err := s.tenantTimezone(ctx, c.TenantID)
	if err != nil {
		return nil, err
	}
	until, err := snoozeMonthThenMondayAt(time.Now(), tz)
	if err != nil {
		return nil, err
	}
	return s.Snooze(ctx, c, taskID, until)
}

// snoozeMonthThenMondayAt is the pure computation behind SnoozeOneMonth.
// Advance 30 days, then advance further to land on a Monday (offset 0 if
// already a Monday).
func snoozeMonthThenMondayAt(now time.Time, tz string) (time.Time, error) {
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.Time{}, fmt.Errorf("loading timezone %q: %w", tz, err)
	}
	local := now.In(loc)
	plus30 := time.Date(local.Year(), local.Month(), local.Day()+30,
		snoozeMonthHourLocal, 0, 0, 0, loc)
	offset := (int(time.Monday) - int(plus30.Weekday()) + 7) % 7
	return plus30.AddDate(0, 0, offset).UTC(), nil
}

// snoozeUntilNextMondayAt is the pure computation behind
// SnoozeUntilNextMonday. "Next Monday" is the nearest future Monday
// counting today's calendar day as not-Monday — so tapping on Monday
// lands you seven days out, not back to 03:00 that same morning.
func snoozeUntilNextMondayAt(now time.Time, tz string) (time.Time, error) {
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.Time{}, fmt.Errorf("loading timezone %q: %w", tz, err)
	}
	local := now.In(loc)
	// Weekday(): Sunday=0, Monday=1, ..., Saturday=6. We want the offset
	// to the next Monday strictly after today; if today is Monday the
	// user means the following week.
	offset := (int(time.Monday) - int(local.Weekday()) + 7) % 7
	if offset == 0 {
		offset = 7
	}
	advanced := time.Date(local.Year(), local.Month(), local.Day()+offset,
		snoozeHourLocal, 0, 0, 0, loc)
	return advanced.UTC(), nil
}

// Snooze hides the task from the caller's swipe feed until `until`. Re-snooze
// overwrites the timestamp. A comment event records the action for the audit
// log — we reuse the existing comment type rather than a new event_type so
// the CHECK constraint stays narrow.
func (s *TaskService) Snooze(ctx context.Context, c *services.Caller, taskID uuid.UUID, until time.Time) (*Task, error) {
	t, err := getTask(ctx, s.pool, c.TenantID, taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, services.ErrNotFound
		}
		return nil, err
	}
	if !s.canRead(ctx, c, t) {
		return nil, services.ErrNotFound
	}
	if !s.canWrite(ctx, c, t) {
		return nil, services.ErrForbidden
	}
	if err := updateTask(ctx, s.pool, c.TenantID, taskID, TaskUpdates{SnoozedUntil: &until}); err != nil {
		return nil, err
	}
	_ = appendEvent(ctx, s.pool, c.TenantID, taskID, &c.UserID, "comment",
		"Snoozed until "+until.Format(time.RFC3339), "", "")
	return getTask(ctx, s.pool, c.TenantID, taskID)
}
