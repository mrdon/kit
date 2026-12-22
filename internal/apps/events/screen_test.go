package events

import (
	"bytes"
	"html/template"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// screenEvent is a published, public event in Denver, two hours long.
func screenEvent(title string, start time.Time, opts ...func(*Event)) Event {
	end := start.Add(2 * time.Hour)
	e := Event{
		ID:         uuid.New(),
		Title:      title,
		Timezone:   "America/Denver",
		StartsAt:   start,
		EndsAt:     &end,
		Status:     StatusPublished,
		Visibility: VisibilityPublic,
		Venue:      VenueOnsite,
		Prominence: ProminenceNormal,
	}
	for _, o := range opts {
		o(&e)
	}
	return e
}

func titles(cards []screenCard) string {
	out := make([]string, len(cards))
	for i, c := range cards {
		out[i] = c.Title
	}
	return strings.Join(out, ",")
}

// A frozen Wednesday noon, passed in rather than read from the clock: these
// tests are about where events land relative to a specific day.
func screenNow(t *testing.T) time.Time {
	return time.Date(2026, 8, 5, 12, 0, 0, 0, denver(t))
}

func TestComposeScreenSortsEventsOntoTheRightSlides(t *testing.T) {
	now := screenNow(t)
	loc := now.Location()
	at := func(m time.Month, d, h int) time.Time { return time.Date(2026, m, d, h, 0, 0, 0, loc) }

	events := []Event{
		screenEvent("Trivia", time.Date(2026, 1, 7, 18, 30, 0, 0, loc), func(e *Event) {
			e.RRule = "FREQ=WEEKLY;BYDAY=WE"
		}),
		screenEvent("Happy Hour", time.Date(2026, 1, 1, 15, 0, 0, 0, loc), func(e *Event) {
			e.RRule = "FREQ=WEEKLY;BYDAY=SU,MO,TU,WE,TH,FR,SA"
			e.Prominence = ProminenceBackground
		}),
		screenEvent("Bike Night", at(8, 7, 18)),
		screenEvent("Anniversary Party", at(8, 22, 14), func(e *Event) { e.Prominence = ProminenceFeatured }),
		screenEvent("Harvest Fest", at(9, 12, 12), func(e *Event) { e.Venue = VenueOffsite; e.Location = "Main St" }),
		screenEvent("Morning Yoga", at(8, 5, 8)),
		screenEvent("Sarah's 40th", at(8, 6, 18), func(e *Event) { e.Visibility = VisibilityPrivate }),
		screenEvent("Next Year", at(12, 20, 18), func(e *Event) { e.Prominence = ProminenceFeatured }),
	}

	s := composeScreen(events, now, "Gravity", "example.com")

	// Tonight is trivia, with happy hour on the strip. Yoga is over, and the
	// private booking never reaches the wall.
	if s.Tonight == nil || s.Tonight.Main == nil || s.Tonight.Main.Title != "Trivia" {
		t.Fatalf("tonight = %+v, want trivia", s.Tonight)
	}
	if s.Tonight.Label != "Tonight" {
		t.Errorf("tonight label = %q", s.Tonight.Label)
	}
	if len(s.Tonight.Also) != 1 || s.Tonight.Also[0].Title != "Happy Hour" || s.Tonight.Also[0].Time != "3 to 5pm" {
		t.Errorf("tonight strip = %+v", s.Tonight.Also)
	}
	// Spotlights: the featured party, then this week's one-off. Trivia has
	// tonight's slide, happy hour is a standing offer, Harvest Fest is offsite
	// and not featured, and December is past the horizon.
	if got, want := titles(s.Spotlight), "Bike Night,Anniversary Party"; got != want {
		t.Errorf("spotlight = %s, want %s", got, want)
	}
	if got := s.Spotlight[1].Relative; got != "In 17 days" {
		t.Errorf("party relative = %q", got)
	}
	if got := s.Spotlight[1].Kicker; got != "Big nights ahead" {
		t.Errorf("party kicker = %q", got)
	}
	// Coming soon starts after this week, and leaves out what has a slide.
	if got := titles(s.Soon); got != "Harvest Fest" {
		t.Errorf("soon = %s", got)
	}
	if len(s.Week) != 7 {
		t.Fatalf("week rows = %d, want one per day (happy hour is daily)", len(s.Week))
	}
	if s.Week[0].Label != "Today" || s.Week[0].Title != "Trivia" {
		t.Errorf("first week row = %+v, want today headlined by trivia", s.Week[0])
	}
	if s.Week[1].Label != "Tomorrow" || s.Week[1].Title != "Happy Hour" {
		t.Errorf("second week row = %+v", s.Week[1])
	}
	for _, d := range s.Week {
		if d.Title == "Sarah's 40th" {
			t.Fatal("a private booking reached the wall")
		}
	}
	// Four posters make the grid; one coming-soon night gets its own slide.
	if got, want := titles(s.Overview), "Trivia,Bike Night,Anniversary Party,Harvest Fest"; got != want {
		t.Errorf("overview = %s, want %s", got, want)
	}
	if got, want := loopKinds(s), "tonight,spot0,spot1,week,grid,spot0"; got != want {
		t.Errorf("loop = %s, want %s", got, want)
	}
}

func loopKinds(s *Screen) string {
	out := make([]string, len(s.Loop))
	for i, l := range s.Loop {
		out[i] = l.Kind
		if l.Kind == "spot" {
			out[i] += strconv.Itoa(l.Spot)
		}
	}
	return strings.Join(out, ",")
}

func TestComposeScreenLoopsTonightAndWeekTwice(t *testing.T) {
	now := screenNow(t)
	loc := now.Location()
	weekly := func(title, rule string, h int, opts ...func(*Event)) Event {
		return screenEvent(title, time.Date(2026, 1, 1, h, 0, 0, 0, loc), append(opts, func(e *Event) {
			e.RRule = rule
		})...)
	}
	events := []Event{
		weekly("Trivia", "FREQ=WEEKLY;BYDAY=WE", 18),
		weekly("Vinyl Night", "FREQ=WEEKLY;BYDAY=MO", 17),
		weekly("Commander Night", "FREQ=WEEKLY;BYDAY=MO,TU", 18),
		weekly("Guesstronauts", "FREQ=WEEKLY;BYDAY=TH", 18),
		weekly("Happy Hour", "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR", 15, func(e *Event) { e.Prominence = ProminenceBackground }),
		screenEvent("Watch Party", time.Date(2026, 8, 9, 11, 0, 0, 0, loc)),
		screenEvent("Cookie Crawl", time.Date(2026, 8, 8, 11, 0, 0, 0, loc)),
		screenEvent("Battles & Brews", time.Date(2026, 9, 1, 17, 30, 0, 0, loc), func(e *Event) {
			e.Prominence = ProminenceFeatured
		}),
	}

	s := composeScreen(events, now, "Gravity", "example.com")

	// Featured first, then this week's one-offs, then the regulars until five;
	// shown soonest first. Commander Night, the latest regular, is cut.
	if got, want := titles(s.Spotlight), "Guesstronauts,Cookie Crawl,Watch Party,Vinyl Night,Battles & Brews"; got != want {
		t.Errorf("spotlight = %s, want %s", got, want)
	}
	if got := s.Spotlight[0].Every; got != "Every Thursday" {
		t.Errorf("guesstronauts every = %q", got)
	}
	if got := s.Spotlight[0].Kicker; got != "Every week" {
		t.Errorf("guesstronauts kicker = %q", got)
	}
	if got, want := loopKinds(s), "tonight,spot0,spot1,week,spot2,tonight,spot3,spot4,grid"; got != want {
		t.Errorf("loop = %s, want %s", got, want)
	}

	s = composeScreen([]Event{weekly("Commander Night", "FREQ=WEEKLY;BYDAY=MO,TU", 18)}, now, "Gravity", "example.com")
	if got := s.Spotlight[0].Every; got != "Every Monday & Tuesday" {
		t.Errorf("two-night every = %q", got)
	}
}

func TestScreenTonightMovesOnWhenTheDayIsDone(t *testing.T) {
	loc := screenNow(t).Location()
	events := []Event{
		screenEvent("Trivia", time.Date(2026, 1, 7, 18, 30, 0, 0, loc), func(e *Event) { e.RRule = "FREQ=WEEKLY;BYDAY=WE" }),
		screenEvent("Happy Hour", time.Date(2026, 1, 1, 15, 0, 0, 0, loc), func(e *Event) {
			e.RRule = "FREQ=WEEKLY;BYDAY=WE,TH"
			e.Prominence = ProminenceBackground
		}),
	}

	// Wednesday 10pm: trivia is over, so the slide is Thursday's happy hour,
	// with no main event to headline it.
	late := time.Date(2026, 8, 5, 22, 0, 0, 0, loc)
	tn := screenTonightFor(events, late)
	if tn == nil || tn.Label != "Tomorrow" || tn.Main != nil || len(tn.Also) != 1 {
		t.Fatalf("late tonight = %+v", tn)
	}

	// Wednesday 9pm, trivia still running: it holds the slide.
	tn = screenTonightFor(events, time.Date(2026, 8, 5, 20, 0, 0, 0, loc))
	if tn == nil || tn.Label != "Tonight" || tn.Main == nil || tn.Main.Title != "Trivia" {
		t.Fatalf("evening tonight = %+v", tn)
	}
}

func TestRelativeDay(t *testing.T) {
	now := screenNow(t)
	loc := now.Location()
	cases := []struct {
		at     time.Time
		allDay bool
		want   string
	}{
		{time.Date(2026, 8, 5, 13, 0, 0, 0, loc), false, "Today"},
		{time.Date(2026, 8, 5, 19, 0, 0, 0, loc), false, "Tonight"},
		{time.Date(2026, 8, 5, 0, 0, 0, 0, loc), true, "Today"},
		{time.Date(2026, 8, 6, 19, 0, 0, 0, loc), false, "Tomorrow"},
		{time.Date(2026, 8, 8, 19, 0, 0, 0, loc), false, "Saturday"},
		{time.Date(2026, 8, 12, 19, 0, 0, 0, loc), false, "In 7 days"},
	}
	for _, c := range cases {
		if got := relativeDay(c.at, now, c.allDay); got != c.want {
			t.Errorf("relativeDay(%s) = %q, want %q", c.at, got, c.want)
		}
	}
}

// The stamp is what reloads a wall screen, so it has to move when the
// programme or the date moves and hold still otherwise.
func TestScreenVersionMovesWithContentAndDate(t *testing.T) {
	now := screenNow(t)
	events := []Event{screenEvent("Bike Night", now.Add(48*time.Hour))}

	a := screenVersion(composeScreen(events, now, "Gravity", ""), nil)
	if b := screenVersion(composeScreen(events, now.Add(time.Hour), "Gravity", ""), nil); a != b {
		t.Error("stamp moved within the same day with nothing changed")
	}
	if b := screenVersion(composeScreen(events, now.AddDate(0, 0, 1), "Gravity", ""), nil); a == b {
		t.Error("stamp did not move at midnight")
	}
	events[0].Title = "Bike Night & BBQ"
	if b := screenVersion(composeScreen(events, now, "Gravity", ""), nil); a == b {
		t.Error("stamp did not move when a title changed")
	}
}

func TestRenderScreen(t *testing.T) {
	now := screenNow(t)
	loc := now.Location()
	poster := uuid.New()
	events := []Event{
		screenEvent("Bike Night <b>", time.Date(2026, 8, 7, 18, 0, 0, 0, loc)),
		screenEvent("Quiz", time.Date(2026, 8, 8, 18, 0, 0, 0, loc)),
		screenEvent("Anniversary", time.Date(2026, 8, 22, 14, 0, 0, 0, loc), func(e *Event) {
			e.Prominence = ProminenceFeatured
			e.HeroAttachmentID = &poster
		}),
	}
	s := composeScreen(events, now, "Gravity", "example.com")
	posters := map[string]template.URL{poster.String(): "data:image/jpeg;base64,AAAA"}

	page, err := renderScreen(s, "v1", posters, nil)
	if err != nil {
		t.Fatalf("renderScreen: %v", err)
	}
	html := string(page)
	for _, want := range []string{
		`data-version="v1"`,
		`Bike Night &lt;b&gt;`,
		`src="data:image/jpeg;base64,AAAA"`,
		`class="s s-week"`, `class="s s-feature kb-a"`, `class="s s-overview"`,
		`data-auto-animate`,
		`style="--i: 2"`,
		`Reveal.initialize`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page is missing %q", want)
		}
	}
	// html/template's marker for a value it refused -- a data URI or style it
	// did not trust renders as this, and on a wall that is a silent blank.
	if strings.Contains(html, "ZgotmplZ") {
		t.Error("page contains a value html/template refused")
	}
	if strings.Contains(html, "s-empty") {
		t.Error("empty slide rendered alongside real ones")
	}
}

func TestRenderScreenWithNothingOn(t *testing.T) {
	s := composeScreen(nil, screenNow(t), "Gravity", "example.com")
	page, err := renderScreen(s, "v1", nil, nil)
	if err != nil {
		t.Fatalf("renderScreen: %v", err)
	}
	if !strings.Contains(string(page), "See what's next at example.com") {
		t.Error("an empty programme should still say something on the wall")
	}
}

func TestScreenPosterFitsAndKeepsShape(t *testing.T) {
	raw := solidPNG(t, 720, 1080) // just over the limit: big images are slow under -race
	out, err := screenPoster(raw)
	if err != nil {
		t.Fatalf("screenPoster: %v", err)
	}
	w, h := decodedSize(t, out)
	if h != screenPosterPx || w != 640 {
		t.Errorf("fitted to %dx%d, want 640x%d", w, h, screenPosterPx)
	}
}

// Through the real route and the real query: the page answers without a
// session, and only public events reach it.
func TestScreenRouteServesPublicEventsOnly(t *testing.T) {
	sf := newSyncFixture(t)
	public := sf.create(t, CreateParams{Title: "Bike Night", StartsAt: defaultFixtureStart(), Visibility: VisibilityPublic})
	sf.publish(t, public)
	private := sf.create(t, CreateParams{Title: "Sarah's 40th", StartsAt: defaultFixtureStart(), Visibility: VisibilityPrivate})
	sf.publish(t, private)

	mux := http.NewServeMux()
	registerScreenRoutes(mux, sf.app)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+sf.tenant.Slug+"/events/screen", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Bike Night") {
		t.Error("public event missing from the screen")
	}
	if strings.Contains(body, "Sarah") {
		t.Error("a private booking reached the screen")
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control = %q", cc)
	}

	ver := httptest.NewRecorder()
	mux.ServeHTTP(ver, httptest.NewRequest(http.MethodGet, "/"+sf.tenant.Slug+"/events/screen.version", nil))
	if !strings.Contains(body, `data-version="`+ver.Body.String()+`"`) {
		t.Errorf("version route %q does not match the page's stamp", ver.Body.String())
	}
}

func solidPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encoding png: %v", err)
	}
	return buf.Bytes()
}

func decodedSize(t *testing.T, raw []byte) (int, int) {
	t.Helper()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decoding: %v", err)
	}
	return cfg.Width, cfg.Height
}

// An event on set dates is a string of separate nights, so coming soon lists
// each one past the week, like events entered one by one -- not just the next
// date, which would drop it whenever that night is on the week slide.
func TestComposeScreenListsEachSetDateInComingSoon(t *testing.T) {
	now := screenNow(t)
	loc := now.Location()
	at := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 17, 30, 0, 0, loc) }

	battles := screenEvent("Battles & Brews", at(8, 11), func(e *Event) {
		e.RDates = []time.Time{at(8, 25), at(9, 8), at(10, 6)}
	})
	watch := screenEvent("Watch Party", at(8, 30))
	s := composeScreen([]Event{battles, watch}, now, "Gravity", "")

	// Aug 11 is this week's; Oct 6 is past the look-ahead.
	if got, want := titles(s.Soon), "Battles & Brews,Watch Party,Battles & Brews"; got != want {
		t.Fatalf("soon = %s, want %s", got, want)
	}
	if s.Soon[0].Date != "Aug 25" || s.Soon[2].Date != "Sep 8" {
		t.Errorf("battles dates = %s, %s", s.Soon[0].Date, s.Soon[2].Date)
	}
	if got := titles(s.Spotlight); got != "Battles & Brews" {
		t.Errorf("spotlight = %s, want this week's night only", got)
	}
	// Three coming-soon nights are enough for a grid of their own.
	last := s.Loop[len(s.Loop)-1]
	if last.Kind != "grid" || last.Title != "Coming soon" || len(last.Cards) != 3 {
		t.Errorf("last slide = %s %q with %d cards, want the coming-soon grid", last.Kind, last.Title, len(last.Cards))
	}
}
