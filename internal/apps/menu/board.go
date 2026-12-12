// Package menu renders a taproom tap list as a full-screen page for a wall
// display, and serves it at a stable public URL a kiosk can be pointed at.
//
// It is the content half of a pair: this app answers "what should the screen
// show", and the kiosk app answers "which screen shows it". They are kept
// apart on purpose. A menu board is authored and re-rendered many times a
// week; a kiosk board is a physical machine that gets repointed once in a
// blue moon. Coupling them would mean every menu edit touched the row a TV
// depends on. Instead this app hands out a URL, and someone pastes that URL
// into a kiosk board once.
//
// The page renders SERVER-SIDE and ships as one self-contained document. The
// screen it feeds hangs on a wall with nobody watching it, so a page that
// needs a working API at paint time is a page that shows a spinner all
// evening. Fonts and the logo are embedded as data URIs for the same reason:
// no external request can fail. The only client-side JavaScript rotates the
// side panel, ticks a clock, and shrinks over-long beer names. If none of it
// runs, the board still shows every tap and the first panel.
//
// Sizing is built for a 55" 1080p screen (~40px per inch), where 46px beer
// names land near 0.8in of cap height -- legible from about fifteen feet and
// comfortable at eight to ten, which is where people stand at the bar.
package menu

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// DefaultPour is the house pour. Rows matching it carry no size label: on a
// seventeen-tap board that is ten labels printed to communicate seven
// exceptions, so the default is stated once in the footer and only the beers
// that differ are marked -- which also makes the smaller, stronger pours
// stand out, since that is where the per-ounce price climbs.
const DefaultPour = "16oz"

// Board is the whole rendered document: what is on tap, and what the side
// panel rotates through.
type Board struct {
	Venue  Venue   `json:"venue"`
	Taps   []Tap   `json:"taps"`
	Panels []Panel `json:"panels"`

	// HappyBanner is the header line while happy hour is on, set at render
	// time by applyHappyHour. Never stored.
	HappyBanner string `json:"-"`

	// Decor is the key of the seasonal decoration showing along the top
	// edge, set at render time from the stored setting and the date. Never
	// stored on the board, like HappyBanner. See decor.go.
	Decor string `json:"-"`
}

// Venue carries the chrome around the tap list.
type Venue struct {
	Wordmark string   `json:"wordmark"`
	Footer   []string `json:"footer"`
}

// Tap is one beer. Price is a bare string rather than cents because it is
// display text on a menu board and never arithmetic -- "6.50" and "8" are
// both correct as written, and rounding either into the other would be wrong.
type Tap struct {
	Section string `json:"section"`
	Name    string `json:"name"`
	Style   string `json:"style"`
	ABV     string `json:"abv"`
	Price   string `json:"price"`
	Size    string `json:"size"`

	// AddedAt is when this row went up on the Untappd board, which is what
	// the "New" badge is derived from. Zero on a hand-authored tap list and on
	// anything scraped before the field existed; both simply go unbadged. See
	// new_badge.go.
	AddedAt time.Time `json:"added_at,omitzero"`

	// HappyPrice is set at render time while happy hour is on and this beer
	// is on it; the row shows it with Price struck through beside it. Never
	// stored: it is a function of the clock, like the New badge.
	HappyPrice string `json:"-"`

	// GlutenReduced is set at render time from the workspace's list, which
	// is kept by beer name in Kit rather than on the tap. Never stored. See
	// gluten_reduced.go.
	GlutenReduced bool `json:"-"`
}

// Panel kinds. Anything else is rejected at validation rather than silently
// rendering an empty box on a wall.
const (
	PanelAgenda = "agenda"
	PanelPoster = "poster"
	PanelCTA    = "cta"
	// PanelSpotlight is a rotation of beers, shown only while on tap; see
	// spotlight.go.
	PanelSpotlight = "spotlight"
)

// Where a non-poster panel's image goes. Behind the text suits a photo that
// only sets the mood; above it suits a logo or anything with its own lettering,
// which a darkened backdrop turns unreadable.
const (
	ImageBackground = "background"
	ImageAbove      = "above"
)

// Panel is one slide in the rotating side rail.
type Panel struct {
	Kind   string  `json:"kind"`
	Label  string  `json:"label"`
	Events []Event `json:"events,omitempty"`

	// Poster. On the other kinds Image is optional and ImageLayout says where
	// it sits: ImageBackground (the default) or ImageAbove.
	Image       string `json:"image,omitempty"`
	ImageLayout string `json:"image_layout,omitempty"`
	Alt         string `json:"alt,omitempty"`

	// CTA.
	Headline string   `json:"headline,omitempty"`
	Body     string   `json:"body,omitempty"`
	Contact  []string `json:"contact,omitempty"`

	// Source fills the panel from the events calendar each time the page
	// loads; see event_panels.go.
	Source string `json:"source,omitempty"`
	// Group puts panels in one slot on the rail: they take turns, one per
	// pass, so adding to a group never makes the rail longer.
	Group string `json:"group,omitempty"`

	// Spotlight.
	Beers []SpotlightBeer `json:"beers,omitempty"`

	// Detail is the style and ABV under a spotlit beer, from the tap list
	// at render time. Never stored.
	Detail string `json:"-"`
	// Feature is set by the expansion, never stored: the panel is a featured
	// poster, shown full size with no label.
	Feature bool `json:"-"`
}

// Event is one dated line in an agenda panel.
type Event struct {
	When  string `json:"when"`
	Time  string `json:"time"`
	Title string `json:"title"`
	Note  string `json:"note"`
}

// ParseBoard decodes and validates a board payload. Unknown fields are
// rejected: a typo'd key in a hand-authored document should fail the push
// rather than quietly render a board missing a section.
func ParseBoard(raw []byte) (*Board, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var b Board
	if err := dec.Decode(&b); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPayloadInvalid, err)
	}
	if err := b.Validate(); err != nil {
		return nil, err
	}
	return &b, nil
}

// Validate enforces the rules that would otherwise show up as a broken wall
// display rather than an error anyone sees.
func (b *Board) Validate() error {
	if len(b.Taps) == 0 {
		return fmt.Errorf("%w: a board needs at least one tap", ErrPayloadInvalid)
	}
	if len(b.Taps) > MaxTaps {
		return fmt.Errorf("%w: %d taps exceeds the %d the layout can show",
			ErrPayloadInvalid, len(b.Taps), MaxTaps)
	}
	for i, t := range b.Taps {
		if strings.TrimSpace(t.Name) == "" {
			return fmt.Errorf("%w: tap %d has no name", ErrPayloadInvalid, i+1)
		}
		if strings.TrimSpace(t.Section) == "" {
			return fmt.Errorf("%w: tap %q has no section", ErrPayloadInvalid, t.Name)
		}
	}
	for i, p := range b.Panels {
		if err := p.validate(i); err != nil {
			return err
		}
	}
	return nil
}

func (p *Panel) validate(i int) error {
	// An image is optional everywhere except a poster, but wherever it
	// appears it must be something the page can inline — the board never
	// fetches at paint time, whichever panel the image is on.
	if p.Image != "" && !strings.HasPrefix(p.Image, AssetRef) &&
		!strings.HasPrefix(p.Image, "data:image/") {
		return fmt.Errorf("%w: panel %d image must be %q plus an uploaded asset key, "+
			"or a data:image/ URI", ErrPayloadInvalid, i+1, AssetRef)
	}
	if err := p.validateEvents(i); err != nil {
		return err
	}
	switch p.ImageLayout {
	case "", ImageBackground, ImageAbove:
	default:
		return fmt.Errorf("%w: panel %d has unknown image_layout %q (want %s or %s)",
			ErrPayloadInvalid, i+1, p.ImageLayout, ImageBackground, ImageAbove)
	}
	switch p.Kind {
	case PanelAgenda:
		if len(p.Events) == 0 && p.Source != SourceWeekly {
			return fmt.Errorf("%w: agenda panel %d has no events", ErrPayloadInvalid, i+1)
		}
	case PanelPoster:
		if p.Image == "" && p.Source != SourceUpcoming && p.Source != SourceTonight && p.Source != SourceFeatured {
			return fmt.Errorf("%w: poster panel %d has no image", ErrPayloadInvalid, i+1)
		}
	case PanelCTA:
		if strings.TrimSpace(p.Headline) == "" {
			return fmt.Errorf("%w: cta panel %d has no headline", ErrPayloadInvalid, i+1)
		}
	case PanelSpotlight:
		return p.validateSpotlight(i)
	default:
		return fmt.Errorf("%w: panel %d has unknown kind %q (want agenda, poster, cta or spotlight)",
			ErrPayloadInvalid, i+1, p.Kind)
	}
	return nil
}

// shortPrice drops trailing zeros from a price for the wall: "6.50" shows as
// "6.5" and "8.00" as "8". The number is there for anyone who looks, but it
// should not read as the loudest thing on the row. The printed menu writes
// prices the same way, so paper and wall quote the same number.
func shortPrice(s string) string {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, ".") {
		return s
	}
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

// SizeLabel is the pour label for a row, empty for the house default.
func (t Tap) SizeLabel() string {
	if t.Size == "" || t.Size == DefaultPour {
		return ""
	}
	return strings.Replace(t.Size, "oz", " oz", 1)
}
