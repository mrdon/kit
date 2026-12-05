package menu

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/square"
)

// The to-go spotlight: what can leave the building, straight from Square.
//
// The website's shop already renders the "Online Shop" category tree staff
// keep in Square (see square.ShopCatalog), so the wall reads the same tree
// rather than a second list typed into the board: a new bottle release shows
// up once it has a photo in Square, a sold-out one drops off, and a price
// change needs no edit here. It renders as a spotlight, one item per pass in
// one slot, so it costs the rail one turn however many items there are.
//
// Only the drink sections are shown. Gear and gift cards are in the shop too,
// but a wall beside the tap list is the place to sell beer to take home.
const SourceToGo = "square:togo"

// toGoSections are the shop sections the wall shows, in the shop's order.
var toGoSections = []string{"Bottles & Cans", "Crowlers", "Growlers", "Kegs"}

// squareImageAsset prefixes the asset key a Square product photo is served
// under, so it can never collide with an image someone stored by hand.
const squareImageAsset = "square-image:"

// expandToGo turns each to-go panel into one spotlight panel per item worth
// showing, all in one group so they share a slot. With nothing to show the
// panel is gone for now, like a spotlight with nothing pouring.
//
// photos holds the items whose photo loaded and passed goodPhoto. An item
// without one is left out: the card is a photo with a caption, and a caption
// alone on the wall reads as broken.
func expandToGo(panels []Panel, sections []square.ShopSection, photos map[string]string, taps []Tap, now time.Time) []Panel {
	out := make([]Panel, 0, len(panels))
	for i, p := range panels {
		if p.Source != SourceToGo {
			out = append(out, p)
			continue
		}
		group := p.Group
		if group == "" {
			group = fmt.Sprintf("togo-%d", i)
		}
		for _, sec := range sections {
			if !isToGoSection(sec.Name) {
				continue
			}
			for _, it := range sec.Items {
				detail, ok := toGoDetail(it, taps, now)
				if !ok || photos[it.ID] == "" {
					continue
				}
				out = append(out, Panel{
					Kind:     PanelSpotlight,
					Label:    p.Label,
					Group:    group,
					Image:    AssetRef + squareImageAsset + it.ID,
					Alt:      it.Name,
					Headline: it.Name,
					Body:     clipBlurb(it.Description),
					Detail:   detail,
				})
			}
		}
	}
	return out
}

func isToGoSection(name string) bool {
	for _, s := range toGoSections {
		if strings.EqualFold(strings.TrimSpace(name), s) {
			return true
		}
	}
	return false
}

// toGoDetail is the line under the name, or false when nothing on the item
// can be bought right now.
//
// An item with a variation per beer (a crowler, a keg) counts only the beers
// on tap: the rest are listed for the shop but cannot be filled today. It
// reads "Any beer on tap · from $10", or "Any soda on tap" for one that fills
// only sodas. Anything else is packaged, and reads as
// its size and price: "750ml Bottle · $22".
func toGoDetail(it square.ShopItem, taps []Tap, now time.Time) (string, bool) {
	// Square marks a variation named after one of our beers with that
	// beer's pour, whether or not it is on tap today.
	perBeer := false
	for _, v := range it.Variations {
		if _, onTap := findTap(taps, v.Name); onTap || v.Pour != nil {
			perBeer = true
			break
		}
	}
	var buyable []square.ShopVariation
	soda := true // every drink it fills is a soda, which has no ABV, as isSoda reads it
	for _, v := range it.Variations {
		if v.SoldOut || v.PriceCents < 0 {
			continue
		}
		tap, onTap := findTap(taps, v.Name)
		if perBeer && !onTap {
			continue
		}
		soda = soda && onTap && strings.TrimSpace(tap.ABV) == ""
		buyable = append(buyable, v)
	}
	if len(buyable) == 0 {
		return "", false
	}
	low, high := priceRange(buyable, now)
	price := shortPrice(dollars(low))
	if low != high {
		price = "from " + price
	}
	if perBeer && soda {
		return "Any soda on tap · " + price, true
	}
	if perBeer {
		return "Any beer on tap · " + price, true
	}
	if len(buyable) == 1 {
		return buyable[0].Name + " · " + price, true
	}
	return price, true
}

// priceRange is the lowest and highest price a customer pays today, a
// running sale counted at its sale price.
func priceRange(vars []square.ShopVariation, now time.Time) (low, high int) {
	for i, v := range vars {
		c := v.PriceCents
		if s := v.Sale; s != nil && !now.Before(s.StartsAt) && (s.EndsAt.IsZero() || now.Before(s.EndsAt)) {
			c = s.PriceCents
		}
		if i == 0 || c < low {
			low = c
		}
		if c > high {
			high = c
		}
	}
	return low, high
}

// clipBlurb fits a Square description into the spotlight's blurb, cutting at
// a word and marking the cut. Square descriptions run to paragraphs; the panel
// has room for three or four lines.
func clipBlurb(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= spotlightBlurbMax {
		return s
	}
	cut := string(r[:spotlightBlurbMax-1])
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,.;:-") + "…"
}

// hasToGo reports whether any panel follows Square, so a board without one
// never calls it.
func hasToGo(panels []Panel) bool {
	for _, p := range panels {
		if p.Source == SourceToGo {
			return true
		}
	}
	return false
}

// applyToGoPanels expands the board's to-go panels in place. With assets
// non-nil it also loads the photos the expanded panels show into it.
//
// If Square cannot be read the panel is left out: a missing photo costs that
// panel, never the tap list beside it.
func (a *App) applyToGoPanels(ctx context.Context, tenantID uuid.UUID, b *Board, assets map[string]string) {
	if !hasToGo(b.Panels) {
		return
	}
	shop, err := toGoShop.get(ctx, tenantID, func() *time.Location { return a.tenantLocation(ctx, tenantID) })
	if err != nil {
		b.Panels = expandToGo(b.Panels, nil, nil, b.Taps, timeNow())
		return
	}
	b.Panels = expandToGo(b.Panels, shop.sections, shop.images, b.Taps, timeNow())
	if assets == nil {
		return
	}
	for _, p := range b.Panels {
		if id, ok := strings.CutPrefix(p.Image, AssetRef+squareImageAsset); ok {
			if uri := shop.images[id]; uri != "" {
				assets[squareImageAsset+id] = uri
			}
		}
	}
}

// toGoStamp changes whenever an expanded to-go panel does, price included,
// so the wall reloads when Square does. Empty when the board has none.
func toGoStamp(panels []Panel) string {
	var parts []string
	for _, p := range panels {
		if strings.HasPrefix(p.Image, AssetRef+squareImageAsset) {
			parts = append(parts, p.Image, p.Headline, p.Detail, p.Body)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return panelStamp(nil, strings.Join(parts, "\x00"))
}
