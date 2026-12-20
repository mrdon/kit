package email

// Just enough colour to notice white ink on white paper.

import (
	"strconv"
	"strings"
)

// shade is what kind of background a colour makes.
type shade int8

const (
	shadeNone  shade = iota // nothing painted: whatever is behind shows
	shadeLight              // white or close to it
	shadeDark               // anything else, including images
)

// paleNames are the named colours that read as white on a white page.
var paleNames = map[string]bool{
	"white": true, "snow": true, "ivory": true, "ghostwhite": true, "whitesmoke": true, "floralwhite": true,
	"mintcream": true, "azure": true, "aliceblue": true, "seashell": true, "lavenderblush": true, "oldlace": true,
	"linen": true, "honeydew": true, "lightyellow": true, "cornsilk": true, "beige": true, "lightcyan": true,
}

// rgbOf parses the colours a mail is likely to use. ok is false for
// anything else (a named colour not in the pale list, a gradient, an
// image), which callers treat as dark.
func rgbOf(v string) (r, g, b int, ok bool) {
	v = strings.TrimSpace(v)
	if f := strings.Fields(v); len(f) > 1 && !strings.Contains(v, "(") {
		v = f[0] // "background: #fff no-repeat"
	}
	switch {
	case paleNames[v]:
		return 255, 255, 255, true
	case v == "black":
		return 0, 0, 0, true
	case strings.HasPrefix(v, "#"):
		return hexColour(v[1:])
	case strings.HasPrefix(v, "rgb"):
		n := numbers.FindAllString(v, -1)
		if len(n) < 3 {
			return 0, 0, 0, false
		}
		var c [3]int
		for i := range c {
			f, _ := strconv.ParseFloat(n[i], 64)
			if strings.Contains(v, "%") {
				f = f * 255 / 100
			}
			c[i] = int(f)
		}
		return c[0], c[1], c[2], true
	case strings.HasPrefix(v, "hsl"):
		n := numbers.FindAllString(v, -1)
		if len(n) < 3 {
			return 0, 0, 0, false
		}
		l, _ := strconv.ParseFloat(n[2], 64)
		grey := int(l * 255 / 100)
		return grey, grey, grey, true // lightness is all that is asked of it
	}
	return 0, 0, 0, false
}

func hexColour(h string) (r, g, b int, ok bool) {
	if len(h) == 3 || len(h) == 4 {
		h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
	}
	if len(h) != 6 && len(h) != 8 {
		return 0, 0, 0, false
	}
	n, err := strconv.ParseUint(h[:6], 16, 32)
	if err != nil {
		return 0, 0, 0, false
	}
	return int(n >> 16), int(n >> 8 & 0xff), int(n & 0xff), true
}

// transparent reports ink with no colour at all.
func transparent(v string) bool {
	if v == "transparent" {
		return true
	}
	if strings.HasPrefix(v, "#") && (len(v) == 9 || len(v) == 5) {
		a := v[len(v)-2:]
		if len(v) == 5 {
			a = v[4:] + v[4:]
		}
		n, err := strconv.ParseUint(a, 16, 16)
		return err == nil && n < 26
	}
	if strings.HasPrefix(v, "rgba") || strings.HasPrefix(v, "hsla") || strings.Contains(v, "/") {
		n := numbers.FindAllString(v, -1)
		if len(n) == 4 {
			a, _ := strconv.ParseFloat(n[3], 64)
			if strings.HasSuffix(strings.TrimRight(v, ") "), "%") {
				a /= 100
			}
			return a < 0.1
		}
	}
	return false
}

// shadeOf classes a background (or an ink) as light or dark.
func shadeOf(v string) shade {
	switch v {
	case "", "none", "transparent", "inherit", "initial", "unset":
		return shadeNone
	}
	r, g, b, ok := rgbOf(v)
	if ok && r >= 200 && g >= 200 && b >= 200 {
		return shadeLight
	}
	return shadeDark
}

// nearWhite is ink that cannot be read on a light page.
func nearWhite(v string) bool {
	r, g, b, ok := rgbOf(v)
	return ok && r >= 235 && g >= 235 && b >= 235
}
