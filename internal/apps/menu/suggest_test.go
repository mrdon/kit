package menu

import (
	"errors"
	"testing"
)

// A slice of a real board, December 2026, with its prices.
func suggestBoard() []Beer {
	pour := func(size, price string) Pour { return Pour{Size: size, Label: size + " Draft", Price: price} }
	return []Beer{
		{Section: "Lagers", Name: "Cerveza Espacial", Style: "Lager - Mexican", ABV: "5.1%", Pours: []Pour{pour("16oz", "6.50"), pour("4oz", "3")}},
		{Section: "Pub Ales", Name: "Little Dipper", Style: "Mild - Dark", ABV: "4%", Pours: []Pour{pour("16oz", "6.50"), pour("4oz", "3")}},
		{Section: "Pale Ales & IPAs", Name: "Wicked Nebula", Style: "IPA - Hazy New England", ABV: "6.5%", Pours: []Pour{pour("16oz", "8"), pour("4oz", "3")}},
		{Section: "Pale Ales & IPAs", Name: "Regular", Style: "IPA - English", ABV: "6.8%", Pours: []Pour{pour("16oz", "7"), pour("4oz", "3")}},
		{Section: "Pale Ales & IPAs", Name: "Acceleration", Style: "IPA - Imperial", ABV: "9.8%", Pours: []Pour{pour("12oz", "8"), pour("4oz", "4")}},
		{Section: "Stouts & Porters", Name: "2026 Tsar Bomba", Style: "Stout - Russian Imperial", ABV: "11%", Pours: []Pour{pour("9oz", "8"), pour("4oz", "4")}},
		{Section: "Non Alcoholic", Name: "Regulus Root Beer", Pours: []Pour{pour("12oz", "4.50"), pour("4oz", "3")}},
		{Section: "Non Alcoholic", Name: "Athletic Can", Pours: []Pour{{Size: "12oz", Label: "12oz Can", Price: "6"}}},
	}
}

func TestSuggestLike(t *testing.T) {
	cases := []struct{ style, abv, want string }{
		{"IPA - West Coast", "6.4", "Wicked Nebula"},
		{"IPA - English", "6.5%", "Regular"},
		{"IPA - Double", "8.9", "Acceleration"},
		{"Pilsner - Czech", "4.8", "Cerveza Espacial"},
		{"Stout - Imperial", "10.5", "2026 Tsar Bomba"},
		{"Amber Ale", "5.5", "Little Dipper"},
		{"", "5", "Cerveza Espacial"},
		{"Root Beer", "", "Regulus Root Beer"},
	}
	rows := suggestBoard()
	for _, c := range cases {
		got, ok := suggestLike(rows, c.style, c.abv)
		if !ok || got.Name != c.want {
			t.Errorf("suggestLike(%q, %q) = %q, want %q", c.style, c.abv, got.Name, c.want)
		}
	}
	if _, ok := suggestLike(rows, "", ""); ok {
		t.Error("nothing typed should suggest nothing")
	}
}

func TestNewStandInTakesEditedPrices(t *testing.T) {
	rows := []Beer{{Section: "IPAs", Name: "Wicked Nebula", Pours: pintPours("8")}}
	got, err := newStandIn(rows, addBeerRequest{
		Name: "Mango Orbit", Like: "Wicked Nebula",
		Prices: map[string]string{"16oz Draft": "$7.50", "4oz Draft": " "},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Pours[0].Price != "7.50" || got.Pours[1].Price != "2" {
		t.Errorf("pours = %+v", got.Pours)
	}
	_, err = newStandIn(rows, addBeerRequest{Name: "Mango Orbit", Like: "Wicked Nebula", Prices: map[string]string{"16oz Draft": "eight"}})
	if !errors.Is(err, ErrPayloadInvalid) {
		t.Errorf("err = %v, want ErrPayloadInvalid", err)
	}
}
