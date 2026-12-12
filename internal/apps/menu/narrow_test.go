package menu

import (
	"strings"
	"testing"
)

// Today's board, 23 taps in eight sections: three columns, nothing lost, in
// the order given, and no column more than a couple of rows taller than
// another.
func TestNarrowColumnsBalanceTheRealBoard(t *testing.T) {
	taps := sectionsFrom([][2]any{
		{"Lagers", 1}, {"Pub Ales", 2}, {"Belgian Styles", 2}, {"Pale Ales & IPAs", 7},
		{"Stouts & Porters", 4}, {"Specialty", 3}, {"Non Alcoholic", 4},
	})
	for i := range taps {
		taps[i].Name = string(rune('A' + i))
	}
	cols := NarrowColumns(taps)
	if len(cols) != 3 {
		t.Fatalf("got %d columns, want 3", len(cols))
	}
	var order []string
	var heights []float64
	for _, c := range cols {
		heights = append(heights, columnHeight(c))
		for _, s := range c {
			for _, tp := range s.Taps {
				order = append(order, tp.Name)
			}
		}
	}
	want := make([]string, len(taps))
	for i, tp := range taps {
		want[i] = tp.Name
	}
	if strings.Join(order, "") != strings.Join(want, "") {
		t.Errorf("taps out of order or lost: got %v", order)
	}
	lo, hi := heights[0], heights[0]
	for _, h := range heights {
		lo, hi = min(lo, h), max(hi, h)
	}
	if hi-lo > 2 {
		t.Errorf("columns unbalanced: heights %v", heights)
	}
}

// A section cut across columns repeats its heading as a continuation, and
// only the piece that starts partway through is marked.
func TestNarrowColumnsMarkContinuations(t *testing.T) {
	cols := NarrowColumns(sectionsFrom([][2]any{{"Pale Ales & IPAs", 12}}))
	for i, c := range cols {
		if len(c) != 1 || c[0].Name != "Pale Ales & IPAs" {
			t.Fatalf("column %d = %+v, want one piece of the section", i, c)
		}
		if got, want := c[0].Continued, i > 0; got != want {
			t.Errorf("column %d Continued = %v, want %v", i, got, want)
		}
		if n := len(c[0].Taps); n != 4 {
			t.Errorf("column %d has %d taps, want 4", i, n)
		}
	}
}

// Too few taps to fill three columns: all of them in the first, none lost.
func TestNarrowColumnsShortList(t *testing.T) {
	cols := NarrowColumns(sectionsFrom([][2]any{{"Lagers", 2}}))
	if len(cols) != 3 || countTaps(cols[0]) != 2 || countTaps(cols[1])+countTaps(cols[2]) != 0 {
		t.Errorf("got %+v", cols)
	}
}

// wideTaps cuts a rendered page down to the wall layout's tap list, for a
// test counting rows: every row is in the page twice, once per layout.
func wideTaps(html string) string {
	start := strings.Index(html, `class="taps taps-wide"`)
	end := strings.Index(html, `class="taps taps-narrow"`)
	if start < 0 || end < start {
		return ""
	}
	return html[start:end]
}

// Both layouts' tap lists are in the page, so whichever the window picks has
// every beer.
func TestRenderCarriesBothLayouts(t *testing.T) {
	b := &Board{Taps: sectionsFrom([][2]any{{"Lagers", 2}, {"Stouts & Porters", 5}})}
	html, err := Render(b, nil, "v1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`class="taps taps-wide"`, `class="taps taps-narrow"`, ".narrow .taps-narrow"} {
		if !strings.Contains(html, want) {
			t.Errorf("page is missing %s", want)
		}
	}
	if got := strings.Count(html, `class="tap-name"`); got != 14 {
		t.Errorf("tap rows = %d, want 7 in each layout", got)
	}
}
