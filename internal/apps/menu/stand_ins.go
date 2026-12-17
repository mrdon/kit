package menu

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
)

// Stand-ins: beers on tap before anyone has put them on the Untappd board.
//
// The menu's tap list comes from Untappd, and a keg is sometimes on before
// its board entry is, which leaves the beer off the wall, off paper and so
// out of Square, where nobody can ring it. A stand-in is a Kit item with
// UntilUntappd set, added from the bar iPad, priced like a beer already on.
// It is temporary by construction: the moment the board lists the same
// beer, the board's row is what both menus show, and the next sync deletes
// the item and says so in a briefing. Its description is filed by name, so
// it carries over to the board's row without anyone retyping it.

// sameBeer reports two spellings of one beer: "Mr. Radar (Nitro)" and
// "Mr Radar Nitro" match, as do names that differ only by a parenthetical.
func sameBeer(a, b string) bool {
	if full := normalizeBeerNameFull(a); full != "" && full == normalizeBeerNameFull(b) {
		return true
	}
	short := normalizeBeerName(a)
	return short != "" && short == normalizeBeerName(b)
}

func listedIn(name string, names []string) bool {
	for _, n := range names {
		if sameBeer(name, n) {
			return true
		}
	}
	return false
}

// standIns lists the stand-in items.
func standIns(items []Beer) []Beer {
	var out []Beer
	for _, e := range items {
		if e.UntilUntappd {
			out = append(out, e)
		}
	}
	return out
}

// withoutListed drops the stand-ins the board now lists, so a beer is never
// on a menu twice in the minutes between Untappd adding it and the sync
// that retires the item.
func withoutListed(items []Beer, listed []string) []Beer {
	out := make([]Beer, 0, len(items))
	for _, e := range items {
		if e.UntilUntappd && listedIn(e.Name, listed) {
			continue
		}
		out = append(out, e)
	}
	return out
}

func tapNamesOf(taps []Tap) []string {
	out := make([]string, 0, len(taps))
	for _, t := range taps {
		out = append(out, t.Name)
	}
	return out
}

func beerNamesOf(rows []Beer) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out
}

// retireStandIns deletes the stand-ins a fresh pull lists and files a
// briefing naming them. Called by the sync after it saves a changed tap
// list; a failure costs only the tidy-up, since the menus already prefer
// the board's row.
func (a *App) retireStandIns(ctx context.Context, tenantID uuid.UUID, taps []Tap) {
	edits, err := LoadEdits(ctx, a.pool, tenantID)
	if err != nil || len(standIns(edits.Items)) == 0 {
		return
	}
	listed := tapNamesOf(taps)
	var gone []string
	for _, e := range standIns(edits.Items) {
		if listedIn(e.Name, listed) {
			gone = append(gone, e.Name)
		}
	}
	if len(gone) == 0 {
		return
	}
	edits.Items = withoutListed(edits.Items, listed)
	if err := SaveEdits(ctx, a.pool, tenantID, edits); err != nil {
		slog.Warn("retiring stand-in beers", "tenant_id", tenantID, "error", err)
		return
	}
	if a.cards == nil {
		return
	}
	body := "These were added by hand until Untappd had them. Untappd lists them now, so the menus use Untappd's rows and the hand-added ones are gone:\n\n- " +
		strings.Join(gone, "\n- ")
	if err := a.cards.CreateBriefing(ctx, tenantID, "Hand-added beers now on Untappd", body, squareCardRoles); err != nil {
		slog.Warn("filing the stand-in briefing", "tenant_id", tenantID, "error", err)
	}
}

// newStandIn builds a stand-in from what the bar iPad sends: the new beer's
// own name, style and ABV, with every pour and price copied from like, a
// beer already on the printed menu. Copying the pours is what makes the
// Square check create it like any other draft beer.
func newStandIn(rows []Beer, req addBeerRequest) (Beer, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return Beer{}, fmt.Errorf("%w: the beer needs a name", ErrPayloadInvalid)
	}
	for _, r := range rows {
		if sameBeer(r.Name, name) {
			return Beer{}, fmt.Errorf("%w: %s is already on the menu", ErrPayloadInvalid, r.Name)
		}
	}
	for _, r := range rows {
		if !sameBeer(r.Name, req.Like) {
			continue
		}
		if len(pricedPours(r)) == 0 {
			return Beer{}, fmt.Errorf("%w: %s has no prices to copy", ErrPayloadInvalid, r.Name)
		}
		section := strings.TrimSpace(req.Section)
		if section == "" {
			section = r.Section
		}
		pours, err := repriced(pricedPours(r), req.Prices)
		if err != nil {
			return Beer{}, err
		}
		return Beer{
			Section:      section,
			Name:         name,
			Style:        strings.TrimSpace(req.Style),
			ABV:          tidyStandInABV(req.ABV),
			Pours:        pours,
			UntilUntappd: true,
		}, nil
	}
	return Beer{}, fmt.Errorf("%w: pick a beer on the menu to copy the prices from", ErrPayloadInvalid)
}

// tidyStandInABV writes the ABV the way the Untappd board does, "6.5%",
// whether someone typed "6.5", "6.5%" or "6.5% ABV".
func tidyStandInABV(s string) string {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "ABV"))
	s = strings.TrimSpace(strings.TrimSuffix(s, "%"))
	if s == "" {
		return ""
	}
	return s + "%"
}

// repriced copies pours with any prices the page changed, keyed by label.
// A blank price keeps the copied one; anything else must read as money.
func repriced(pours []Pour, prices map[string]string) ([]Pour, error) {
	out := append([]Pour(nil), pours...)
	for i, p := range out {
		price := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(prices[p.Label]), "$"))
		if price == "" {
			continue
		}
		if _, ok := pourCents(price); !ok {
			return nil, fmt.Errorf("%w: %q is not a price for the %s", ErrPayloadInvalid, prices[p.Label], p.Label)
		}
		out[i].Price = price
	}
	return out, nil
}
