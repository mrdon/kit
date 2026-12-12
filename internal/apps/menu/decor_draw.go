package menu

import (
	"encoding/base64"
	"fmt"
	"math"
	"strings"
)

// Drawing the decorations.
//
// Every theme is the same wire draped in shallow swags along the top edge,
// with something hung on it: bulbs, hearts, shamrocks, stars, eggs, leaves or
// pennants. Like the starfield, each is generated once at package load as an
// inline SVG, so a theme costs a few KB of markup and every reload draws the
// same string.
//
// Static on purpose: a glow is baked into the image rather than animated. A
// twinkle means repainting blurred shapes every frame on whatever cheap box is
// driving the TV, for an effect nobody reads from across the room.
const (
	decorWidth  = 1920
	decorHeight = 60

	// One swag of wire between hooks, how far it sags, and where the hooks
	// sit. The sag is kept shallow so the lowest ornament clears the logo.
	decorSwag = 160
	decorSag  = 18
	decorTop  = 6
)

// decorStyle is what hangs on the wire and how.
type decorStyle struct {
	// shape draws one ornament at the origin, hanging down from it, in fill.
	shape func(fill string) string
	// colors cycle along the string.
	colors []string
	// perSwag is how many hang on each swag.
	perSwag int
	// glow puts a soft halo behind each one: lights glow, leaves do not.
	glow bool
	// follow turns each ornament with the wire, as a pennant sewn to it
	// does. Otherwise it hangs nearly straight down, tipped a little.
	follow bool
}

var (
	winterStyle    = decorStyle{shape: bulbShape, colors: []string{"#ff5a4e", "#ffc247", "#4fd18b", "#fff1d0", "#6fb7ff"}, perSwag: 3, glow: true}
	halloweenStyle = decorStyle{shape: bulbShape, colors: []string{"#ff8a1f", "#9b5cff", "#9dff4a"}, perSwag: 3, glow: true}
	heartStyle     = decorStyle{shape: heartShape, colors: []string{"#ff4f6d", "#ffb3c4", "#e8304f", "#fff1f3"}, perSwag: 3, glow: true}
	shamrockStyle  = decorStyle{shape: shamrockShape, colors: []string{"#4fd18b", "#2fa35e", "#8be3a5"}, perSwag: 3}
	eggStyle       = decorStyle{shape: eggShape, colors: []string{"#f7b8d2", "#bfe3ff", "#fff2a8", "#c9f2c7", "#dcc8ff"}, perSwag: 3}
	starStyle      = decorStyle{shape: starShape, colors: []string{"#ff4a4a", "#ffffff", "#4f8dff"}, perSwag: 3, glow: true}
	leafStyle      = decorStyle{shape: leafShape, colors: []string{"#d9622b", "#e3a33b", "#b8401f", "#a8743a"}, perSwag: 3}
	flagBunting    = decorStyle{shape: pennantShape, colors: []string{"#d8343f", "#f4f1ea", "#2f5fb3"}, perSwag: 5, follow: true}
	// Bavarian blue and white, the colours of the Munich festival.
	bavarianBunting = decorStyle{shape: pennantShape, colors: []string{"#4a90d9", "#f4f6fb"}, perSwag: 5, follow: true}
)

// decorURIs holds every theme's drawing, built once at startup.
var decorURIs = buildDecorURIs()

func buildDecorURIs() map[string]string {
	out := make(map[string]string, len(decorThemes))
	for _, t := range decorThemes {
		out[t.Key] = drawDecor(t.style)
	}
	return out
}

// drawDecor draws the wire as a run of quadratic swags and hangs the style's
// ornaments along it. Base64 for the same reason as the starfield: a raw SVG
// data URI fails silently on one bad escape.
func drawDecor(s decorStyle) string {
	var wire, items strings.Builder
	fmt.Fprintf(&wire, "M0 %d", decorTop)
	i := 0
	for x := 0; x < decorWidth; x += decorSwag {
		fmt.Fprintf(&wire, " Q%d %d %d %d", x+decorSwag/2, decorTop+2*decorSag, x+decorSwag, decorTop)
		for n := range s.perSwag {
			t := (float64(n) + 0.5) / float64(s.perSwag)
			px := float64(x) + decorSwag*t
			// The point on the swag: B(t) of the quadratic, whose ends sit at
			// decorTop and whose control point is twice the sag below them.
			py := float64(decorTop) + 4*(1-t)*t*decorSag
			angle := (t - 0.5) * -40
			if s.follow {
				angle = math.Atan2(4*decorSag*(1-2*t), decorSwag) * 180 / math.Pi
			}
			c := s.colors[i%len(s.colors)]
			i++
			fmt.Fprintf(&items, `<g transform="translate(%.1f %.1f) rotate(%.0f)">`, px, py, angle)
			if s.glow {
				fmt.Fprintf(&items, `<g opacity=".45" filter="url(#glow)">%s</g>`, s.shape(c))
			}
			items.WriteString(s.shape(c) + `</g>`)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d">`,
		decorWidth, decorHeight, decorWidth, decorHeight)
	b.WriteString(`<defs><filter id="glow" x="-150%" y="-150%" width="400%" height="400%">` +
		`<feGaussianBlur stdDeviation="5"/></filter></defs>`)
	fmt.Fprintf(&b, `<path d="%s" fill="none" stroke="#2b3742" stroke-width="2.2"/>`, wire.String())
	b.WriteString(items.String())
	b.WriteString(`</svg>`)
	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(b.String()))
}

// The ornaments. Each hangs from the origin and is no more than about 24px
// long, so the lowest one on a swag stays clear of the header's logo.

// hook is the short thread an ornament hangs from.
func hook(to float64) string {
	return fmt.Sprintf(`<line x1="0" y1="0" x2="0" y2="%.0f" stroke="#2b3742" stroke-width="1.4"/>`, to)
}

func bulbShape(fill string) string {
	return `<rect x="-3" y="0" width="6" height="6" rx="1" fill="#3a4651"/>` +
		fmt.Sprintf(`<ellipse cx="0" cy="13" rx="5.5" ry="8.5" fill="%s"/>`, fill)
}

func heartShape(fill string) string {
	return hook(6) + fmt.Sprintf(`<path d="M0 23C-11 15-11 6-5.5 5.5C-2.5 5.2 0 7.5 0 9.5`+
		`C0 7.5 2.5 5.2 5.5 5.5C11 6 11 15 0 23Z" fill="%s"/>`, fill)
}

func shamrockShape(fill string) string {
	return hook(4) + fmt.Sprintf(`<g fill="%s"><circle cx="0" cy="8.5" r="4.4"/>`+
		`<circle cx="-4.6" cy="13.5" r="4.4"/><circle cx="4.6" cy="13.5" r="4.4"/></g>`+
		`<path d="M0 14Q1 19 3 22" fill="none" stroke="%s" stroke-width="1.8"/>`, fill, fill)
}

func starShape(fill string) string {
	var pts []string
	for k := range 10 {
		r := 9.0
		if k%2 == 1 {
			r = 3.8
		}
		a := float64(k)*math.Pi/5 - math.Pi/2
		pts = append(pts, fmt.Sprintf("%.1f,%.1f", r*math.Cos(a), 14+r*math.Sin(a)))
	}
	return hook(5) + fmt.Sprintf(`<polygon points="%s" fill="%s"/>`, strings.Join(pts, " "), fill)
}

func eggShape(fill string) string {
	return hook(5) + fmt.Sprintf(`<path d="M0 5C5 5 7.5 13 7.5 16.5C7.5 20.5 4.5 23.5 0 23.5`+
		`C-4.5 23.5-7.5 20.5-7.5 16.5C-7.5 13-5 5 0 5Z" fill="%s"/>`, fill) +
		`<path d="M-7.2 15L-3.6 12.8L0 15L3.6 12.8L7.2 15" fill="none" stroke="#fff" stroke-width="1.4" opacity=".75"/>`
}

func leafShape(fill string) string {
	return hook(4) + fmt.Sprintf(`<path d="M0 4C8 9 9 17 0 25C-9 17-8 9 0 4Z" fill="%s"/>`, fill) +
		`<path d="M0 6V23M0 12L4 9M0 16L-4 13M0 19L4 16" fill="none" stroke="#000" stroke-width="1" opacity=".25"/>`
}

func pennantShape(fill string) string {
	return fmt.Sprintf(`<path d="M-11 0H11L0 21Z" fill="%s"/>`, fill)
}
