package menu

import "math"

// The narrow layout: what the board becomes in a frame too small for the wall
// layout, like the 1440x810 hole the trivia overlay leaves for it.
//
// The page picks the layout itself, from the size of the window it is in (see
// the script in board.html.tmpl), so whatever frames the menu does not have
// to know it exists. Both sets of columns are rendered and CSS shows one.
//
// The wall layout scaled into that hole drew every beer at three quarters of
// its size, and the side rail took a quarter of the width. The narrow layout
// drops the rail and spreads the taps over three columns instead of two. The
// tap list is bound by height, not width, so it is the third column that buys
// the bigger type: two columns without the rail fit to the same size as
// before.

// NarrowColumns divides the tap list across the narrow layout's three columns.
func NarrowColumns(taps []Tap) [][]Section {
	return balanceThree(sectionsOf(taps))
}

// balanceThree picks the two cuts that leave the tallest of three columns as
// short as possible, since the tallest column is what the fit pass sizes the
// whole list to. Ties go to the cuts whose columns are closest in height.
//
// Like balanceColumns, every pair of cuts is tried rather than walking a
// running total, because a cut inside a section repeats its heading and moves
// the best cut. At twenty-odd taps that is a few hundred candidates.
func balanceThree(sections []Section) [][]Section {
	var rows []rowPos
	for si, sec := range sections {
		for ri := range sec.Taps {
			rows = append(rows, rowPos{si, ri})
		}
	}
	if len(rows) < 3 {
		return [][]Section{sections, nil, nil}
	}

	bestA, bestB := 0, 0
	bestTall, bestSpread := math.Inf(1), math.Inf(1)
	for a := 1; a < len(rows)-1; a++ {
		for b := a + 1; b < len(rows); b++ {
			hs := []float64{
				columnHeight(sliceRows(sections, rows, 0, a)),
				columnHeight(sliceRows(sections, rows, a, b)),
				columnHeight(sliceRows(sections, rows, b, len(rows))),
			}
			tall, short := math.Max(hs[0], math.Max(hs[1], hs[2])), math.Min(hs[0], math.Min(hs[1], hs[2]))
			if tall < bestTall || (tall == bestTall && tall-short < bestSpread) {
				bestA, bestB, bestTall, bestSpread = a, b, tall, tall-short
			}
		}
	}
	return [][]Section{
		sliceRows(sections, rows, 0, bestA),
		sliceRows(sections, rows, bestA, bestB),
		sliceRows(sections, rows, bestB, len(rows)),
	}
}

// rowPos is one tap's place in the section list: which section, which row.
type rowPos struct{ sec, row int }

// sliceRows returns rows [from, to) as sections, repeating the heading of a
// section the slice starts partway through and marking it Continued.
func sliceRows(sections []Section, rows []rowPos, from, to int) []Section {
	var out []Section
	cur := -1
	for _, p := range rows[from:to] {
		if p.sec != cur {
			cur = p.sec
			out = append(out, Section{Name: sections[p.sec].Name, Continued: p.row > 0})
		}
		last := &out[len(out)-1]
		last.Taps = append(last.Taps, sections[p.sec].Taps[p.row])
	}
	return out
}
