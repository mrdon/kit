package menu

import (
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/mrdon/kit/internal/auth"
)

// Suggesting which beer on tap a new one is priced like.
//
// There is no price list to read: what a beer costs is whatever the taproom
// charges for beers like it today. So the suggestion is the nearest beer on
// the board, by style family first and strength second, and the new beer
// copies its pours and prices as a starting point that staff adjust by hand.
// Reading the live board means a price change is picked up the next time
// anyone adds a beer, with nothing to keep in step.

// styleFamilies maps words in an Untappd style to the family that prices
// alike. Order matters: the first family with a matching word wins, so
// "Stout - Imperial" is a stout before it is anything imperial.
var styleFamilies = []struct {
	family string
	words  []string
}{
	{"soda", []string{"soda", "root beer", "hop water", "kombucha"}},
	{"seltzer", []string{"seltzer"}},
	{"stout", []string{"stout", "porter"}},
	{"sour", []string{"sour", "gose", "berliner", "lambic", "wild"}},
	{"belgian", []string{"belgian", "quad", "tripel", "dubbel", "saison", "abbey", "farmhouse"}},
	{"barleywine", []string{"barleywine", "wheatwine"}},
	{"ipa", []string{"ipa"}},
	{"pale", []string{"pale ale", "apa"}},
	{"pub", []string{"mild", "esb", "bitter", "amber", "red", "brown", "scottish", "winter warmer"}},
	{"lager", []string{"lager", "pilsner", "pils", "helles", "kolsch", "kölsch", "märzen", "marzen", "bock", "cream ale", "blonde"}},
	{"wheat", []string{"wheat", "hefeweizen", "witbier", "wit"}},
}

func styleFamily(style string) string {
	s := strings.ToLower(style)
	for _, f := range styleFamilies {
		for _, w := range f.words {
			if strings.Contains(s, w) {
				return f.family
			}
		}
	}
	return ""
}

// rowFamily is a board row's family. Untappd gives our sodas no style and
// no ABV, so a row with no ABV is a soda whatever its style says.
func rowFamily(r Beer) string {
	if isSoda(r) {
		return "soda"
	}
	return styleFamily(r.Style)
}

func abvNumber(s string) (float64, bool) {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "ABV")), "%"))
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil && f >= 0
}

// suggestLike picks the beer on tap a new one should be priced like. Style
// family outweighs strength: a 6.5% IPA is priced like the 8% IPA before
// the 6.4% lager. The exact same style breaks ties, which is what puts an
// English IPA beside the English IPA rather than the hazies. Only beers with
// a draft pour are candidates, since a stand-in is a keg.
func suggestLike(rows []Beer, style, abv string) (Beer, bool) {
	fam := styleFamily(style)
	strength, hasABV := abvNumber(abv)
	if fam == "" && !hasABV {
		return Beer{}, false
	}
	best, bestScore := Beer{}, math.Inf(1)
	for _, r := range rows {
		if !isTap(r) || len(pricedPours(r)) == 0 {
			continue
		}
		score := 0.0
		if fam != "" && rowFamily(r) != fam {
			score += 4
		}
		if hasABV {
			if v, ok := abvNumber(r.ABV); ok {
				score += math.Abs(v - strength)
			} else {
				score += 4 // no ABV is a soda: never the nearest beer
			}
		}
		if strings.EqualFold(strings.TrimSpace(r.Style), strings.TrimSpace(style)) {
			score -= 0.5
		}
		if score < bestScore {
			best, bestScore = r, score
		}
	}
	return best, bestScore < math.Inf(1)
}

func (a *App) handleSuggestLike(w http.ResponseWriter, r *http.Request) {
	tenant := auth.TenantFromContext(r.Context())
	state, err := LoadPrintState(r.Context(), a.pool, tenant.ID)
	if err != nil {
		a.writeBeerError(w, tenant.ID, err)
		return
	}
	q := r.URL.Query()
	like, ok := suggestLike(state.Rows, q.Get("style"), q.Get("abv"))
	if !ok {
		writeJSON(w, http.StatusOK, map[string]string{"like": ""})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"like": like.Name})
}
