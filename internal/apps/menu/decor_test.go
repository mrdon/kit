package menu

import (
	"strings"
	"testing"
	"time"
)

func TestDecorCalendar(t *testing.T) {
	denver, _ := time.LoadLocation("America/Denver")
	at := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 12, 0, 0, 0, denver) }
	cases := []struct {
		day  time.Time
		want string
	}{
		{at(2026, time.February, 6), ""},
		{at(2026, time.February, 14), "valentines"},
		{at(2026, time.March, 17), "st-patricks"},
		{at(2026, time.April, 5), "easter"}, // Easter Sunday 2026
		{at(2026, time.March, 29), "easter"},
		{at(2026, time.May, 22), "memorial-day"}, // Friday before 25 May
		{at(2026, time.May, 25), "memorial-day"},
		{at(2026, time.July, 4), "fourth-of-july"},
		{at(2026, time.September, 4), "labor-day"}, // Friday before 7 Sep
		{at(2026, time.September, 19), "oktoberfest"},
		{at(2026, time.October, 4), "oktoberfest"},
		{at(2026, time.October, 31), "halloween"},
		{at(2026, time.November, 26), "thanksgiving"},
		{at(2026, time.December, 12), "winter"},
		{at(2027, time.January, 2), "winter"},
		{at(2027, time.January, 3), ""},
	}
	for _, c := range cases {
		if got := activeDecor(DecorAuto, c.day, denver); got != c.want {
			t.Errorf("%s: got %q, want %q", c.day.Format("2006-01-02"), got, c.want)
		}
	}
}

func TestDecorModes(t *testing.T) {
	denver, _ := time.LoadLocation("America/Denver")
	december := time.Date(2026, time.December, 12, 12, 0, 0, 0, denver)
	if got := activeDecor(DecorOff, december, denver); got != "" {
		t.Errorf("off shows %q", got)
	}
	if got := activeDecor("halloween", december, denver); got != "halloween" {
		t.Errorf("a forced theme should show whatever the date, got %q", got)
	}
	if validDecorMode("christmas") {
		t.Error("an unknown theme must be refused, not stored and silently ignored")
	}
	if decorVersion("winter", "v1") == decorVersion("", "v1") {
		t.Error("the version must move when a decoration comes on, or the wall never sees it")
	}
}

func TestEasterSunday(t *testing.T) {
	for year, want := range map[int]string{2024: "03-31", 2025: "04-20", 2026: "04-05", 2027: "03-28"} {
		if got := easterSunday(year).Format("01-02"); got != want {
			t.Errorf("Easter %d: got %s, want %s", year, got, want)
		}
	}
}

func TestDecorIsStableAndOnlyWhenShowing(t *testing.T) {
	// A wall display that reloads should come back to the same string, so
	// each theme is drawn once at startup.
	if buildDecorURIs()["winter"] != decorURIs["winter"] {
		t.Error("decorations are not deterministic")
	}
	b := &Board{Venue: Venue{Wordmark: "G"}, Taps: []Tap{tap("Lagers", "Beer", DefaultPour)}}
	plain, err := Render(b, nil, "v1")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(plain, `<div class="decor">`) {
		t.Error("no decoration set, yet the page carries one")
	}
	b.Decor = "valentines"
	html, err := Render(b, nil, "v1")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !strings.Contains(html, `<div class="decor">`) || !strings.Contains(html, ".decor{background-image:url(data:image/svg+xml;base64,") {
		t.Error("decoration missing from the rendered page")
	}
}
