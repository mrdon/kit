package events

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// The events screen: a looping slideshow for a TV on the taproom wall.
//
// It is the third view of the same rows, after the website feed and the table
// topper, and it borrows from both rather than inventing a fourth idea of what
// is on. The week slide IS the topper's week -- one band per day, the same
// billing, the same trimmed copy -- so the card on the table and the screen
// above it can never disagree about Wednesday.
//
// The visibility rule is the feed's: only published, public events, decided
// by IsPubliclyVisible. The URL is open, like the menu's, because the screen
// has no credentials to present and everything on it is already on the
// website.

const (
	// screenHorizonDays is how far ahead anything on the screen reaches. A
	// featured night is the one that looks furthest, because it is announced
	// well before it is on the week slide.
	screenHorizonDays = 90
	// screenSoonDays bounds the coming-soon list. Past six weeks a date is a
	// save-the-date, and those are what the featured spotlights are for.
	screenSoonDays = 45
	screenWeekDays = 7

	// screenSpotlightMax caps the one-event slides. Each costs the loop about
	// as long as the Tonight and week slides it sits between, and past five
	// the wait to see either of those again is longer than a glance up.
	screenSpotlightMax = 5
	// screenAlsoMax keeps the Tonight slide's strip to what fits under it.
	screenAlsoMax = 4
	// screenOverviewMax is the grid: six posters is what reads from the bar.
	screenOverviewMax = 6
	// screenSoonMax caps coming soon, which fills a grid when it can.
	screenSoonMax = 6
	// screenGridMin is the fewest posters worth a grid. Below it a grid is
	// two lonely cards, and each gets a slide of its own instead.
	screenGridMin = 3
)

// screenCard is one event as a slide shows it.
type screenCard struct {
	EventID  string
	Title    string
	Summary  string
	Location string
	Offsite  bool
	Featured bool
	Day      string // "SAT"
	Date     string // "Oct 11"
	DayNum   string // "11"
	Month    string // "OCT"
	Long     string // "Saturday, October 11"
	Time     string // "6pm"; empty for all-day
	Relative string // "Tonight", "Tomorrow", "In 15 days"
	Every    string // "Every Wednesday" for a weekly night, else empty
	Kicker   string // the spotlight's heading: "Big nights ahead", "Every week"
	PosterID string

	posterID *uuid.UUID
	at       time.Time
	// standing marks a standing offer. Unexported, so it stays out of the
	// version stamp: it only steers selection, and nothing renders it.
	standing bool
}

// screenDay is one row of the week slide: a topper band plus the labels a
// screen needs that a printed card does not.
type screenDay struct {
	Label    string // "Today", "Tomorrow", or "" for a plain weekday
	Day      string // "SAT"
	Date     string // "Sep 27"
	Time     string
	Title    string
	Bullets  []string
	PosterID string

	posterID *uuid.UUID
}

// screenTonight is the Tonight slide: the day's main event, if it has one,
// and a strip of everything else on that day that is not over yet.
type screenTonight struct {
	Label string // "Tonight", "Today" or "Tomorrow"
	Main  *screenCard
	Also  []screenAlso
}

// screenAlso is one line of the Tonight strip.
type screenAlso struct {
	Title string
	Time  string
}

// screenSlide is one stop in the loop. A "spot" slide shows one card, with a
// pager across its run; a "grid" slide shows several as posters.
type screenSlide struct {
	Kind   string // "tonight", "week", "grid", "spot"
	Spot   int
	Card   *screenCard
	PagerN int
	Cards  []screenCard
	Kicker string
	Title  string
}

// Screen is everything the slideshow shows. Its JSON form -- posters as ids,
// not bytes -- is what the version stamp hashes, so the fields a slide renders
// must all be exported.
type Screen struct {
	Venue     string
	Site      string
	Today     string // the local date, so the stamp rolls over at midnight
	Tonight   *screenTonight
	Week      []screenDay
	Overview  []screenCard
	Spotlight []screenCard
	Soon      []screenCard
	Loop      []screenSlide
}

// Empty reports whether there is nothing at all to show.
func (s *Screen) Empty() bool {
	return len(s.Loop) == 0
}

// buildScreen assembles the slideshow for right now.
func (a *App) buildScreen(ctx context.Context, tenant *models.Tenant) (*Screen, error) {
	settings, err := getSettings(ctx, a.pool, tenant.ID)
	if err != nil {
		return nil, err
	}
	loc := settings.Loc()
	now := timeNow().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	horizon := today.AddDate(0, 0, screenHorizonDays)

	events, err := listEvents(ctx, a.pool, tenant.ID, ListFilter{
		Status:     StatusPublished,
		Visibility: VisibilityPublic,
		From:       &today,
		To:         &horizon,
		Limit:      500,
	})
	if err != nil {
		return nil, fmt.Errorf("listing screen events: %w", err)
	}
	return composeScreen(events, now, tenant.Name, siteHost(settings.PublicURLTemplate)), nil
}

// composeScreen is the pure half of buildScreen, split out so the selection
// rules can be tested without a database.
//
// The loop is mostly one event per slide. Tonight comes round twice, with the
// week list once and the poster grid once, and the spotlights A to E and up
// to three coming-soon nights S between them:
//
//	Tonight, A, B, This week, C, Tonight, D, E, What's on, Coming soon
//
// What's on and Coming soon are poster grids when they have screenGridMin
// posters or more; below that, What's on is left to the spotlights and each
// coming-soon night gets a slide of its own. Anything with nothing to show is
// left out rather than padded.
func composeScreen(events []Event, now time.Time, venue, site string) *Screen {
	today := dayStart(now)
	weekEnd := today.AddDate(0, 0, screenWeekDays)

	s := &Screen{Venue: venue, Site: site, Today: today.Format("2006-01-02")}
	s.Tonight = screenTonightFor(events, now)
	s.Week = screenWeek(events, now)
	s.Overview = overviewCards(events, now, today.AddDate(0, 0, screenHorizonDays))
	taken := map[string]bool{}
	if s.Tonight != nil && s.Tonight.Main != nil {
		taken[s.Tonight.Main.EventID] = true
	}
	s.Spotlight = screenSpotlights(events, now, weekEnd, taken)
	// A night with its own slide is not listed again; a later date of the
	// same series still is.
	spotlit := map[string]bool{}
	for _, c := range s.Spotlight {
		spotlit[c.EventID+c.Date] = true
	}
	for _, c := range soonCards(events, now, weekEnd, today.AddDate(0, 0, screenSoonDays)) {
		if !spotlit[c.EventID+c.Date] && len(s.Soon) < screenSoonMax {
			c.Kicker = "Coming soon"
			s.Soon = append(s.Soon, c)
		}
	}
	s.Loop = screenLoop(s)
	return s
}

// screenLoop lays the slides out in the order composeScreen describes.
func screenLoop(s *Screen) []screenSlide {
	var loop []screenSlide
	add := func(kind string, ok bool) {
		if ok {
			loop = append(loop, screenSlide{Kind: kind})
		}
	}
	cards := func(list []screenCard, from, to int) {
		for i := from; i < min(to, len(list)); i++ {
			loop = append(loop, screenSlide{Kind: "spot", Spot: i, Card: &list[i], PagerN: len(list)})
		}
	}
	grid := func(list []screenCard, kicker, title string) {
		loop = append(loop, screenSlide{Kind: "grid", Cards: list, Kicker: kicker, Title: title})
	}
	add("tonight", s.Tonight != nil)
	cards(s.Spotlight, 0, 2)
	add("week", len(s.Week) > 0)
	if len(s.Spotlight) > 2 {
		cards(s.Spotlight, 2, 3)
		add("tonight", s.Tonight != nil)
		cards(s.Spotlight, 3, 5)
	}
	if len(s.Overview) >= screenGridMin {
		grid(s.Overview, "Coming up", "What's on")
	}
	if len(s.Soon) >= screenGridMin {
		grid(s.Soon, "Save the date", "Coming soon")
	} else {
		cards(s.Soon, 0, len(s.Soon))
	}
	return loop
}

// overviewCards is the poster grid: one card per event at its next night,
// soonest first. One card per event, not per night: weekly trivia is one
// thing that is on, and eight copies of it would push everything else off.
// Standing offers are left to the week slide, so they never crowd out the
// nights people plan around.
func overviewCards(events []Event, now, horizon time.Time) []screenCard {
	var out []screenCard
	for i := range events {
		e := &events[i]
		if !e.IsPubliclyVisible() || e.IsStandingOffer() {
			continue
		}
		if occ := nextOccurrence(e, now, horizon); occ != nil {
			out = append(out, newScreenCard(e, occ.Start.In(now.Location()), now))
		}
	}
	slices.SortStableFunc(out, func(a, b screenCard) int { return a.at.Compare(b.at) })
	return out[:min(len(out), screenOverviewMax)]
}

// screenTonightFor is today's slide while anything is left on today, and
// tomorrow's once today is done: at closing, "nothing left tonight" is not
// worth a slide, and tomorrow is what someone leaving wants to know.
//
// The main event is a real night here -- never a standing offer, which is
// what the strip is for -- featured first, then soonest.
func screenTonightFor(events []Event, now time.Time) *screenTonight {
	type item struct {
		e   *Event
		occ Occurrence
	}
	for off := range 2 {
		day := dayStart(now).AddDate(0, 0, off)
		var items []item
		for i := range events {
			e := &events[i]
			if !e.IsPubliclyVisible() || e.Venue == VenueOffsite {
				continue
			}
			for _, occ := range e.Occurrences(day, day.AddDate(0, 0, 1)) {
				if !occ.End.Before(now) {
					items = append(items, item{e, occ})
					break
				}
			}
		}
		if len(items) == 0 {
			continue
		}
		slices.SortStableFunc(items, func(a, b item) int { return a.occ.Start.Compare(b.occ.Start) })
		main := -1
		for i, it := range items {
			if onTheWall(it.e) && (main < 0 || it.e.IsFeatured() && !items[main].e.IsFeatured()) {
				main = i
			}
		}
		t := &screenTonight{}
		for i, it := range items {
			if i == main {
				c := newScreenCard(it.e, it.occ.Start.In(now.Location()), now)
				t.Main = &c
				continue
			}
			if len(t.Also) == screenAlsoMax {
				continue
			}
			a := screenAlso{Title: strings.TrimSpace(it.e.Title)}
			if !it.e.AllDay {
				a.Time = timeRange(it.occ.Start.In(now.Location()), it.occ.End.In(now.Location()))
			}
			t.Also = append(t.Also, a)
		}
		switch {
		case off == 1:
			t.Label = "Tomorrow"
		case t.Main != nil:
			t.Label = t.Main.Relative
		case now.Hour() >= 17:
			t.Label = "Tonight"
		default:
			t.Label = "Today"
		}
		return t
	}
	return nil
}

// screenSpotlights picks the one-event slides: featured nights up to the
// horizon, then this week's one-off nights, then the weekly regulars, cut to
// screenSpotlightMax in that order and then shown soonest first. Standing
// offers never get one; they are on the Tonight strip and the week slide.
func screenSpotlights(events []Event, now, weekEnd time.Time, taken map[string]bool) []screenCard {
	type pick struct {
		c    screenCard
		tier int
	}
	horizon := dayStart(now).AddDate(0, 0, screenHorizonDays)
	var picks []pick
	for i := range events {
		e := &events[i]
		if !e.IsPubliclyVisible() || e.IsStandingOffer() || taken[e.ID.String()] {
			continue
		}
		occ := nextOccurrence(e, now, horizon)
		if occ == nil {
			continue
		}
		at := occ.Start.In(now.Location())
		thisWeek := at.Before(weekEnd)
		c := newScreenCard(e, at, now)
		var tier int
		switch {
		case e.IsFeatured():
			tier, c.Kicker = 0, "Big nights ahead"
		case e.Venue == VenueOffsite || !thisWeek:
			continue
		case e.RRule == "":
			tier, c.Kicker = 1, "Coming up"
		default:
			tier, c.Kicker = 2, "Every week"
		}
		if e.RRule != "" {
			c.Every = everyDaysLong(weekdaysOn(e, now, weekEnd))
			if !e.IsFeatured() {
				c.Kicker = "Every week"
			}
		}
		picks = append(picks, pick{c, tier})
	}
	slices.SortStableFunc(picks, func(a, b pick) int {
		if a.tier != b.tier {
			return a.tier - b.tier
		}
		return a.c.at.Compare(b.c.at)
	})
	picks = picks[:min(len(picks), screenSpotlightMax)]
	slices.SortStableFunc(picks, func(a, b pick) int { return a.c.at.Compare(b.c.at) })
	out := make([]screenCard, len(picks))
	for i, p := range picks {
		out[i] = p.c
	}
	return out
}

// weekdaysOn is which days a repeating event falls on in the coming week.
func weekdaysOn(e *Event, now, weekEnd time.Time) []time.Weekday {
	var days []time.Weekday
	for _, occ := range e.Occurrences(dayStart(now), weekEnd) {
		if d := occ.Start.In(now.Location()).Weekday(); !slices.Contains(days, d) {
			days = append(days, d)
		}
	}
	slices.Sort(days)
	return days
}

// soonCards is the look-ahead: what happens after this week, soonest first.
//
// An event with a list of set dates gets a card per date, the same as if each
// had been entered on its own: a monthly Battles & Brews is a string of
// separate nights to plan around, and showing only the next one would drop it
// off the list whenever that night falls inside the week slide. A rule-based
// series still gets one card at its next date -- weekly trivia here would be
// the week slide again, and it would never be past the week anyway.
func soonCards(events []Event, now, weekEnd, soonEnd time.Time) []screenCard {
	var out []screenCard
	for i := range events {
		e := &events[i]
		if !e.IsPubliclyVisible() || e.IsStandingOffer() {
			continue
		}
		perDate := e.RRule == "" && len(e.RDates) > 0
		for _, occ := range e.Occurrences(dayStart(now), soonEnd) {
			if occ.End.Before(now) {
				continue
			}
			at := occ.Start.In(now.Location())
			if !at.Before(weekEnd) {
				out = append(out, newScreenCard(e, at, now))
			}
			if !perDate {
				break
			}
		}
	}
	slices.SortStableFunc(out, func(a, b screenCard) int { return a.at.Compare(b.at) })
	return out[:min(len(out), screenSoonMax)]
}

func newScreenCard(e *Event, at, now time.Time) screenCard {
	c := screenCard{
		EventID:  e.ID.String(),
		Title:    strings.TrimSpace(e.Title),
		Summary:  screenSummary(e),
		Location: strings.TrimSpace(e.Location),
		Offsite:  e.Venue == VenueOffsite,
		Featured: e.IsFeatured(),
		Day:      strings.ToUpper(at.Format("Mon")),
		Date:     at.Format("Jan 2"),
		DayNum:   at.Format("2"),
		Month:    strings.ToUpper(at.Format("Jan")),
		Long:     at.Format("Monday, January 2"),
		Relative: relativeDay(at, now, e.AllDay),
		posterID: e.HeroAttachmentID,
		at:       at,
		standing: e.IsStandingOffer(),
	}
	if !e.AllDay {
		c.Time = topperTime(at)
	}
	if e.HeroAttachmentID != nil {
		c.PosterID = e.HeroAttachmentID.String()
	}
	return c
}

// screenWeek is the topper's week, starting today rather than on Sunday: a
// screen on a Friday should be showing the weekend and what follows it, not
// a Monday that has already happened.
func screenWeek(events []Event, now time.Time) []screenDay {
	today := dayStart(now)
	rows := topperRowsSince(events, today, today.AddDate(0, 0, screenWeekDays), today.Location(), now)
	out := make([]screenDay, 0, len(rows))
	for _, r := range rows {
		d := screenDay{
			Day:      r.Day,
			Date:     r.at.Format("Jan 2"),
			Time:     r.Time,
			Title:    r.Title,
			Bullets:  r.Bullets,
			posterID: r.posterID,
		}
		if r.posterID != nil {
			d.PosterID = r.posterID.String()
		}
		// Compared as dates, not as a duration: across a DST change a day is
		// 23 or 25 hours long, and dividing would miscount the one after it.
		switch r.at.Format(time.DateOnly) {
		case today.Format(time.DateOnly):
			d.Label = "Today"
		case today.AddDate(0, 0, 1).Format(time.DateOnly):
			d.Label = "Tomorrow"
		}
		out = append(out, d)
	}
	return out
}

// screenSummary is the one line under a title. The summary is written for
// exactly this; failing that, the first real line of the description.
func screenSummary(e *Event) string {
	for _, line := range topperSource(e) {
		line = strings.TrimSpace(stripBulletMarker(line))
		if keepsALine(line) {
			return truncateWords(line, 140)
		}
	}
	return ""
}

// relativeDay says when, the way someone standing at the bar thinks about it.
func relativeDay(at, now time.Time, allDay bool) string {
	days := int(dayStart(at).Sub(dayStart(now)).Hours()/24 + 0.5)
	switch {
	case days <= 0 && !allDay && at.Hour() >= 17:
		return "Tonight"
	case days <= 0:
		return "Today"
	case days == 1:
		return "Tomorrow"
	case days < screenWeekDays:
		return at.Format("Monday")
	default:
		return fmt.Sprintf("In %d days", days)
	}
}

// dayStart is local midnight on t's own date.
func dayStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}
