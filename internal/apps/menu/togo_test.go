package menu

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/square"
)

func toGoFixture() []square.ShopSection {
	pint := &square.ShopPour{Ounces: 16, PriceCents: 700}
	return []square.ShopSection{
		{Name: "Bottles & Cans", Items: []square.ShopItem{
			{ID: "bottle", Name: "BA Tsar Bomba 750ml", ImageURL: "https://img/bottle", Description: "Aged in bourbon barrels.",
				Variations: []square.ShopVariation{{Name: "750ml Bottle", PriceCents: 2000}}},
			{ID: "gone", Name: "Cerveza Espacial 6-Pack", ImageURL: "https://img/gone",
				Variations: []square.ShopVariation{{Name: "12oz 6-pack", PriceCents: 1250, SoldOut: true}}},
			{ID: "nophoto", Name: "Mystery Can",
				Variations: []square.ShopVariation{{Name: "Can", PriceCents: 600}}},
		}},
		{Name: "Crowlers", Items: []square.ShopItem{
			{ID: "crowler", Name: "Crowler To Go", ImageURL: "https://img/crowler", Description: "32oz crowler of any beer on tap.",
				Variations: []square.ShopVariation{
					{Name: "Little Dipper", PriceCents: 1100, Pour: pint},
					{Name: "Wicked Nebula", PriceCents: 1200, Pour: pint},
					{Name: "Mars Water", PriceCents: 1000, Pour: pint}, // not on tap: does not set "from"
				}},
		}},
		{Name: "Gear", Items: []square.ShopItem{
			{ID: "hat", Name: "Hat", ImageURL: "https://img/hat", Variations: []square.ShopVariation{{Name: "One size", PriceCents: 2500}}},
		}},
	}
}

func TestExpandToGoShowsWhatCanGoHomeToday(t *testing.T) {
	taps := []Tap{{Name: "Little Dipper", ABV: "4%"}, {Name: "Wicked Nebula", ABV: "6.5%"}}
	panels := []Panel{
		{Kind: PanelPoster, Image: "asset:x"},
		{Kind: PanelSpotlight, Label: "To go", Source: SourceToGo},
	}

	photos := map[string]string{"bottle": "data:image/jpeg;base64,x", "gone": "data:image/jpeg;base64,x",
		"crowler": "data:image/jpeg;base64,x", "hat": "data:image/jpeg;base64,x"}
	got := expandToGo(panels, toGoFixture(), photos, taps, time.Now())

	if len(got) != 3 {
		t.Fatalf("got %d panels, want the poster, the bottle and the crowler: %+v", len(got), got)
	}
	bottle, crowler := got[1], got[2]
	if bottle.Headline != "BA Tsar Bomba 750ml" || bottle.Detail != "750ml Bottle · $20" ||
		bottle.Image != AssetRef+squareImageAsset+"bottle" || bottle.Label != "To go" {
		t.Errorf("bottle = %+v", bottle)
	}
	if crowler.Detail != "Any beer on tap · from $11" {
		t.Errorf("crowler detail = %q", crowler.Detail)
	}
	if bottle.Group == "" || bottle.Group != crowler.Group {
		t.Errorf("items do not share a slot: %q, %q", bottle.Group, crowler.Group)
	}

	// Nothing on tap and the bottle sold out too: the panel is gone.
	shop := toGoFixture()
	shop[0].Items[0].Variations[0].SoldOut = true
	if got := expandToGo(panels, shop, photos, nil, time.Now()); len(got) != 1 {
		t.Errorf("empty to-go panel left %d panels", len(got))
	}

	// A photo that did not load, or was refused, takes its item off.
	delete(photos, "crowler")
	if got := expandToGo(panels, toGoFixture(), photos, taps, time.Now()); len(got) != 2 {
		t.Errorf("item with no usable photo still shown: %d panels", len(got))
	}
}

func TestToGoDetailSaysSodaForASodaCrowler(t *testing.T) {
	taps := []Tap{{Name: "Punch Out Soda"}, {Name: "Little Dipper", ABV: "4%"}}
	it := square.ShopItem{Variations: []square.ShopVariation{{Name: "Punch Out Soda", PriceCents: 800}}}
	if got, _ := toGoDetail(it, taps, time.Now()); got != "Any soda on tap · $8" {
		t.Errorf("soda crowler = %q", got)
	}
}

func TestToGoDetailCountsARunningSale(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	it := square.ShopItem{Variations: []square.ShopVariation{{Name: "750ml Bottle", PriceCents: 2200,
		Sale: &square.ShopSale{PriceCents: 1800, StartsAt: now.Add(-time.Hour)}}}}
	if got, _ := toGoDetail(it, nil, now); got != "750ml Bottle · $18" {
		t.Errorf("running sale = %q", got)
	}
	it.Variations[0].Sale.StartsAt = now.Add(time.Hour)
	if got, _ := toGoDetail(it, nil, now); got != "750ml Bottle · $22" {
		t.Errorf("sale not started = %q", got)
	}
}

func TestClipBlurbCutsAtAWord(t *testing.T) {
	long := strings.Repeat("roasty malt ", 30)
	got := clipBlurb(long)
	if n := len([]rune(got)); n > spotlightBlurbMax {
		t.Errorf("blurb is %d runes, over %d", n, spotlightBlurbMax)
	}
	if !strings.HasSuffix(got, "malt…") && !strings.HasSuffix(got, "roasty…") {
		t.Errorf("blurb not cut at a word: %q", got)
	}
	if got := clipBlurb("  Short\n and sweet. "); got != "Short and sweet." {
		t.Errorf("short blurb = %q", got)
	}
}

func TestToGoPanelValidation(t *testing.T) {
	ok := Panel{Kind: PanelSpotlight, Label: "To go", Source: SourceToGo}
	if err := ok.validate(0); err != nil {
		t.Errorf("to-go spotlight refused: %v", err)
	}
	withBeers := ok
	withBeers.Beers = []SpotlightBeer{{Name: "x", Image: "asset:x", Blurb: "y"}}
	if err := withBeers.validate(0); !errors.Is(err, ErrPayloadInvalid) {
		t.Errorf("to-go spotlight with beers: err = %v", err)
	}
	wrongKind := Panel{Kind: PanelCTA, Headline: "h", Source: SourceToGo}
	if err := wrongKind.validate(0); !errors.Is(err, ErrPayloadInvalid) {
		t.Errorf("to-go on a cta: err = %v", err)
	}
	// expandSpotlight must leave it for expandToGo rather than drop it for
	// having no beers.
	if got := expandSpotlight([]Panel{ok}, nil); len(got) != 1 {
		t.Errorf("expandSpotlight dropped the to-go panel")
	}
}

func TestToGoCacheReadsSquareOnceAndKeepsALastGoodCopy(t *testing.T) {
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	prev := timeNow
	timeNow = func() time.Time { return at }
	t.Cleanup(func() { timeNow = prev })

	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2000, 1000))); err != nil {
		t.Fatal(err)
	}
	reads, photos := 0, 0
	var fail error
	c := &toGoCache{
		tenants: map[uuid.UUID]*toGoShopData{},
		read: func(context.Context, uuid.UUID, *time.Location) ([]square.ShopSection, error) {
			reads++
			return toGoFixture(), fail
		},
		photo: func(context.Context, string) ([]byte, error) { photos++; return buf.Bytes(), nil },
	}
	tenant := uuid.New()
	loc := func() *time.Location { return time.UTC }

	shop, err := c.get(context.Background(), tenant, loc)
	if err != nil {
		t.Fatal(err)
	}
	// Two in the drink sections have photos (the sold-out can still gets
	// one: it may be back before the next read); the hat is not fetched.
	if photos != 3 || !strings.HasPrefix(shop.images["bottle"], "data:image/jpeg;base64,") || shop.images["hat"] != "" {
		t.Errorf("photos fetched = %d, images = %v", photos, keys(shop.images))
	}
	if _, err := c.get(context.Background(), tenant, loc); err != nil || reads != 1 {
		t.Errorf("second get read Square again: reads = %d, err = %v", reads, err)
	}

	// Past the TTL Square is down: the last copy stands, photos not refetched.
	at = at.Add(toGoTTL + time.Minute)
	fail = errors.New("square down")
	if got, err := c.get(context.Background(), tenant, loc); err != nil || got != shop || reads != 2 {
		t.Errorf("stale fallback: got %p want %p, reads = %d, err = %v", got, shop, reads, err)
	}
	// Past the stale limit it gives up.
	at = at.Add(toGoStale)
	if _, err := c.get(context.Background(), tenant, loc); err == nil {
		t.Errorf("served a copy older than %s", toGoStale)
	}
}

func TestShrinkJPEGFitsTheLongEdge(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1440, 2880))); err != nil {
		t.Fatal(err)
	}
	out, err := shrinkJPEG(buf.Bytes(), 720, nil)
	if err != nil {
		t.Fatal(err)
	}
	img, _, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 360 || b.Dy() != 720 {
		t.Errorf("shrunk to %dx%d, want 360x720", b.Dx(), b.Dy())
	}
}

func TestGoodPhotoRefusesSmallAndStretched(t *testing.T) {
	for _, c := range []struct {
		w, h int
		ok   bool
	}{
		{1400, 933, true},  // a landscape six-pack
		{933, 1400, true},  // a bottle
		{600, 400, true},   // just big enough
		{300, 450, false},  // a thumbnail
		{2400, 800, false}, // a banner
		{500, 1500, false}, // too tall
	} {
		if err := goodPhoto(c.w, c.h); (err == nil) != c.ok {
			t.Errorf("goodPhoto(%d, %d) = %v, want ok=%v", c.w, c.h, err, c.ok)
		}
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
