package menu

import (
	"fmt"
	"strings"
)

// A drink that leaves the menu has its Square item archived, so the register
// and the online shop stop offering it, and unarchived again if it comes back
// (see unarchive). Archiving keeps the item, its prices and its sales
// history; nothing is deleted.
//
// Kit keeps no list of the drinks it has seen, so a tap drink's item is told
// by its shape: it rings a taster (every tap is priced in one) and reports
// in the same category as a drink pouring now. That leaves alone what was
// never on Untappd: fountain soda, cans, food, the to-go items. A catch-all
// button such as "Misc Beer", for whatever has no button of its own, is
// never a menu drink and is left alone too.
//
// A tap list that loads short would make every missing drink look gone, so
// when more than half as many items would be archived as there are drinks
// on tap, none are and the check says why.

// archiveOffMenu plans the archiving of each tap drink's item no row names.
func (p *planner) archiveOffMenu() {
	named := map[string]bool{}
	cats := map[string]bool{}
	taps := 0
	for _, b := range p.rows {
		if it, ok := p.cat.match(b.Name); ok {
			named[it.ID] = true
			if b.OnTap() {
				taps++
				cats[reportingCategory(it)] = true
			}
		}
		// A near name is a rename a person has been asked about.
		if it, ok := p.cat.near(b.Name); ok {
			named[it.ID] = true
		}
	}
	delete(cats, "")
	if taps == 0 {
		p.plan.Notes = append(p.plan.Notes, "no drink on tap matches a Square item, so none were archived")
		return
	}
	var gone []sqItem
	for _, it := range p.cat.Items {
		if it.Archived || named[it.ID] || isCatchAll(it) || !cats[reportingCategory(it)] {
			continue
		}
		if v, ok := it.variation(tasterPour); !ok || v.Cents < 0 {
			continue
		}
		gone = append(gone, it)
	}
	if len(gone) > taps/2 {
		p.plan.Notes = append(p.plan.Notes, fmt.Sprintf(
			"%d Square drinks are off a tap list of %d, more than looks right, so none were archived", len(gone), taps))
		return
	}
	for _, it := range gone {
		item, _, ok := itemWrite(it, true, nil)
		if !ok {
			continue
		}
		p.count(sqCount{ObjectID: it.ID, Item: item,
			Summary: it.Name + ": off the menu, so archived in Square"})
	}
}

// reportingCategory is the category an item's sales report under, or its
// first category when Square names none.
func reportingCategory(it sqItem) string {
	data := obj(it.Raw, "item_data")
	if id := str(obj(data, "reporting_category"), "id"); id != "" {
		return id
	}
	if cats := objs(data, "categories"); len(cats) > 0 {
		return str(cats[0], "id")
	}
	return ""
}

// isCatchAll is a register button for anything without one of its own.
func isCatchAll(it sqItem) bool {
	return strings.HasPrefix(nameKey(it.Name), "misc")
}
