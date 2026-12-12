package menu

import (
	"encoding/base64"
	"fmt"
	"strings"
)

// The holiday lights are a string of bulbs draped along the top edge of the
// board, above the header. Like the starfield they are generated once at
// package load as an inline SVG, so they cost a few KB of markup and every
// reload draws the same string.
//
// They are always in the page and the page's own clock shows them (see the
// season check in board.html.tmpl), so a board already on the wall lights up
// on the first of December and goes dark after the second of January without
// a deploy or a reload.
//
// Static on purpose: the glow is baked into the image rather than animated.
// A twinkle means repainting blurred shapes every frame on whatever cheap box
// is driving the TV, for an effect nobody reads from across the room.
const (
	lightsWidth  = 1920
	lightsHeight = 60

	// One swag of wire between hooks, how far it sags, and where the hooks
	// sit. The sag is kept shallow so the lowest bulb clears the logo.
	lightsSwag = 160
	lightsSag  = 18
	lightsTop  = 6
)

// lightsColors cycle along the string. Saturated enough to read as Christmas
// lights against the navy, with warm white and the brand's amber among them so
// the string does not fight the board's gold.
var lightsColors = []string{"#ff5a4e", "#ffc247", "#4fd18b", "#fff1d0", "#6fb7ff"}

// lightsURI is the string of lights, built once at startup.
var lightsURI = buildLights()

// buildLights draws the wire as a run of quadratic swags and hangs three bulbs
// on each, tilted to follow the curve. Base64 for the same reason as the
// starfield: a raw SVG data URI fails silently on one bad escape.
func buildLights() string {
	var wire, bulbs strings.Builder
	fmt.Fprintf(&wire, "M0 %d", lightsTop)
	i := 0
	for x := 0; x < lightsWidth; x += lightsSwag {
		fmt.Fprintf(&wire, " Q%d %d %d %d", x+lightsSwag/2, lightsTop+2*lightsSag, x+lightsSwag, lightsTop)
		for _, t := range []float64{0.2, 0.5, 0.8} {
			px := float64(x) + lightsSwag*t
			// The point on the swag: B(t) of the quadratic, whose ends sit at
			// lightsTop and whose control point is twice the sag below them.
			py := float64(lightsTop) + 2*(1-t)*t*2*lightsSag
			c := lightsColors[i%len(lightsColors)]
			i++
			fmt.Fprintf(&bulbs, `<g transform="translate(%.1f %.1f) rotate(%.0f)">`+
				`<rect x="-3" y="0" width="6" height="6" rx="1" fill="#3a4651"/>`+
				`<ellipse cx="0" cy="13" rx="9" ry="12" fill="%s" opacity=".45" filter="url(#glow)"/>`+
				`<ellipse cx="0" cy="13" rx="5.5" ry="8.5" fill="%s"/></g>`,
				px, py, (t-0.5)*-40, c, c)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d">`,
		lightsWidth, lightsHeight, lightsWidth, lightsHeight)
	b.WriteString(`<defs><filter id="glow" x="-150%" y="-150%" width="400%" height="400%">` +
		`<feGaussianBlur stdDeviation="5"/></filter></defs>`)
	fmt.Fprintf(&b, `<path d="%s" fill="none" stroke="#2b3742" stroke-width="2.2"/>`, wire.String())
	b.WriteString(bulbs.String())
	b.WriteString(`</svg>`)
	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(b.String()))
}
