package menu

import (
	"errors"
	"strings"
	"testing"
)

func pintPours(price string) []Pour {
	return []Pour{
		{Size: "16oz", Label: "16oz Draft", Price: price},
		{Size: "4oz", Label: "4oz Draft", Price: "2"},
		{Size: "64oz", Label: "64oz Growler", Price: "26"},
	}
}

func TestSameBeer(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"Mr. Radar (Nitro)", "Mr Radar Nitro", true},
		{"Mr. Radar (Nitro)", "mr radar", true},
		{"Wicked Nebula", "wicked  nebula", true},
		{"Wicked Nebula", "Nebula", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := sameBeer(c.a, c.b); got != c.want {
			t.Errorf("sameBeer(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestNewStandInCopiesPrices(t *testing.T) {
	rows := []Beer{{Section: "IPAs", Name: "Wicked Nebula", Style: "IPA - Hazy", ABV: "6.5%", Pours: pintPours("8")}}
	got, err := newStandIn(rows, addBeerRequest{Name: " Mango Orbit ", Style: "IPA - Hazy", ABV: "6.8", Like: "wicked nebula"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Mango Orbit" || got.Section != "IPAs" || got.ABV != "6.8%" || !got.UntilUntappd {
		t.Errorf("stand-in = %+v", got)
	}
	if len(got.Pours) != len(rows[0].Pours) || got.Pours[0].Price != "8" {
		t.Errorf("pours = %+v, want a copy of Wicked Nebula's", got.Pours)
	}
	got.Pours[0].Price = "99"
	if rows[0].Pours[0].Price != "8" {
		t.Error("the stand-in shares its pours with the beer it copied")
	}
}

func TestNewStandInRefuses(t *testing.T) {
	rows := []Beer{{Section: "IPAs", Name: "Wicked Nebula", Pours: pintPours("8")}, {Section: "IPAs", Name: "No Price"}}
	cases := map[string]addBeerRequest{
		"no name":       {Like: "Wicked Nebula"},
		"already on":    {Name: "Wicked Nebula", Like: "Wicked Nebula"},
		"no like":       {Name: "Mango Orbit"},
		"unknown like":  {Name: "Mango Orbit", Like: "Nope"},
		"like unpriced": {Name: "Mango Orbit", Like: "No Price"},
	}
	for name, req := range cases {
		if _, err := newStandIn(rows, req); !errors.Is(err, ErrPayloadInvalid) {
			t.Errorf("%s: err = %v, want ErrPayloadInvalid", name, err)
		}
	}
}

func TestTidyStandInABV(t *testing.T) {
	for in, want := range map[string]string{"6.5": "6.5%", "6.5%": "6.5%", "6.5% ABV": "6.5%", " ": ""} {
		if got := tidyStandInABV(in); got != want {
			t.Errorf("tidyStandInABV(%q) = %q, want %q", in, got, want)
		}
	}
}

// The minutes between Untappd listing a beer and the sync retiring its
// stand-in must not print it twice. Cans are never dropped this way.
func TestApplyRowsPrefersTheBoardsRow(t *testing.T) {
	rows := []Beer{{Section: "IPAs", Name: "Mango Orbit", Pours: pintPours("8")}}
	ov := Overrides{Edits: Edits{Items: []Beer{
		{Section: "IPAs", Name: "Mango Orbit", Pours: pintPours("7"), UntilUntappd: true},
		{Section: "IPAs", Name: "Mango Orbit", Pours: pintPours("7")},
		{Section: "IPAs", Name: "Comet Tail", Pours: pintPours("7"), UntilUntappd: true},
	}}}
	got := ov.applyRows(rows)
	var names []string
	for _, r := range got {
		names = append(names, r.Name+"@"+r.Pours[0].Price)
	}
	want := "Mango Orbit@8,Mango Orbit@7,Comet Tail@7"
	if strings.Join(names, ",") != want {
		t.Errorf("rows = %v, want %s", names, want)
	}
}

func TestApplyBoardPrefersTheBoardsRow(t *testing.T) {
	b := &Board{Taps: []Tap{{Section: "IPAs", Name: "Mango Orbit", Price: "8", Size: "16oz"}}}
	ov := Overrides{Edits: Edits{Items: []Beer{
		{Section: "IPAs", Name: "Mango Orbit", Pours: pintPours("7"), UntilUntappd: true},
	}}}
	ov.applyBoard(b)
	if len(b.Taps) != 1 || b.Taps[0].Price != "8" {
		t.Errorf("taps = %+v, want only the board's row", b.Taps)
	}
}

func TestMissingDescriptionsCountsStandIns(t *testing.T) {
	state := &PrintState{
		Rows:  []Beer{{Section: "IPAs", Name: "Wicked Nebula"}},
		Notes: map[string]string{"wicked nebula": "Juicy."},
	}
	ov := Overrides{Edits: Edits{Items: []Beer{
		{Section: "IPAs", Name: "Mango Orbit", UntilUntappd: true},
		{Section: "Non Alcoholic", Name: "Athletic Run Wild"},
	}}}
	if got := missingDescriptions(state, ov); strings.Join(got, ",") != "Mango Orbit" {
		t.Errorf("missing = %v, want [Mango Orbit]", got)
	}
}
