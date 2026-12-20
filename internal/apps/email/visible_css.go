package email

// Reading enough CSS to tell that an element is kept from its reader.
// This is not a CSS engine: it knows the declarations that hide text and
// the selectors a stylesheet can pin them on, and errs towards treating
// a doubtful element as hidden, since nothing honest is styled this way.

import (
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

var (
	atStatement = regexp.MustCompile(`^\s*@[^{};]*;`)
	styleBlock  = regexp.MustCompile(`(?is)<style[^>]*>(.*?)</style>`)
	cssComments = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssEscape   = regexp.MustCompile(`\\([0-9a-fA-F]{1,6})[ \t\n\f]?|\\(.)`)
	important   = regexp.MustCompile(`!\s*important`)
	cssNum      = regexp.MustCompile(`^(-?\d*\.?\d+)\s*([a-z%]*)$`)
	numbers     = regexp.MustCompile(`-?\d*\.?\d+`)
)

// cleanCSS takes out what a stylesheet can use to spell a property so
// that a simple reader misses it: comments and character escapes.
func cleanCSS(css string) string {
	css = cssComments.ReplaceAllString(css, "")
	if !strings.Contains(css, `\`) {
		return css
	}
	return cssEscape.ReplaceAllStringFunc(css, func(m string) string {
		sub := cssEscape.FindStringSubmatch(m)
		if sub[1] == "" {
			return sub[2]
		}
		n, err := strconv.ParseInt(sub[1], 16, 32)
		if err != nil || n == 0 {
			return ""
		}
		return string(rune(n))
	})
}

// declarations parses a declaration block. A later declaration of the
// same property wins, as it does in a browser.
func declarations(style string) map[string]string {
	decl := map[string]string{}
	for d := range strings.SplitSeq(strings.ToLower(cleanCSS(style)), ";") {
		k, v, ok := strings.Cut(d, ":")
		if !ok {
			continue
		}
		v = strings.Join(strings.Fields(important.ReplaceAllString(v, "")), " ")
		decl[strings.TrimSpace(k)] = v
	}
	return decl
}

// declHides reports whether a declaration block keeps its element off
// the screen: not displayed, invisible, too small to read, transparent,
// clipped away, scaled to nothing, or pushed off the page.
func declHides(decl map[string]string) bool {
	if len(decl) == 0 {
		return false
	}
	switch {
	case decl["display"] == "none", decl["visibility"] == "hidden", decl["visibility"] == "collapse",
		decl["mso-hide"] == "all", decl["content-visibility"] == "hidden":
		return true
	case tinyFont(decl["font-size"]), faint(decl["opacity"]), isZero(decl["line-height"]):
		return true
	case clipsOverflow(decl) && (tinyBox(decl["height"]) || tinyBox(decl["width"]) ||
		tinyBox(decl["max-height"]) || tinyBox(decl["max-width"])):
		return true
	case clipped(decl["clip"]), clipped(decl["clip-path"]), scaledAway(decl["transform"]), scaledAway(decl["scale"]),
		scaledAway(decl["zoom"]):
		return true
	case decl["color"] != "" && (transparent(decl["color"]) ||
		decl["color"] == decl["background-color"] || decl["color"] == decl["background"]):
		return true
	}
	for _, k := range []string{"text-indent", "left", "top", "right", "bottom", "margin-left", "margin-top", "margin-right"} {
		if n, ok := cssPixels(decl[k]); ok && (n <= -100 || n >= 1000) {
			return true
		}
	}
	return false
}

// clipsOverflow: a tiny box hides its content only if the content is
// cut off at the box; height:0 alone lets it spill out and show.
func clipsOverflow(decl map[string]string) bool {
	for _, k := range []string{"overflow", "overflow-x", "overflow-y"} {
		if v := decl[k]; v != "" && v != "visible" && v != "auto" && v != "scroll" {
			return true
		}
	}
	return false
}

func cssNumber(v string) (n float64, unit string, ok bool) {
	m := cssNum.FindStringSubmatch(v)
	if m == nil {
		return 0, "", false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	return n, m[2], err == nil
}

// cssPixels is a length in pixels, near enough to compare with a limit.
func cssPixels(v string) (float64, bool) {
	n, unit, ok := cssNumber(v)
	if !ok {
		return 0, false
	}
	switch unit {
	case "em", "rem", "ch", "ex":
		return n * 16, true
	case "%", "vw", "vh":
		return n * 6, true // of a mail column some 600px wide
	case "in":
		return n * 96, true
	case "cm":
		return n * 38, true
	}
	return n, true
}

func isZero(v string) bool {
	n, _, ok := cssNumber(v)
	return ok && n == 0
}

// tinyFont: text at two pixels or less is a line, not writing.
func tinyFont(v string) bool {
	if v == "xx-small" {
		return false
	}
	n, ok := cssPixels(v)
	return ok && n <= 2
}

// tinyBox: a box a pixel across shows nothing of what is in it.
func tinyBox(v string) bool {
	n, ok := cssPixels(v)
	return ok && n <= 1
}

func faint(v string) bool {
	n, unit, ok := cssNumber(v)
	if unit == "%" {
		n /= 100
	}
	return ok && n < 0.1
}

// clipped covers clip: rect(0,0,0,0) and its one-pixel variants, and
// clip-path shapes with nothing inside them.
func clipped(v string) bool {
	nums := numbers.FindAllString(v, -1)
	switch {
	case strings.HasPrefix(v, "rect("):
		if len(nums) != 4 {
			return false
		}
		for _, s := range nums {
			if n, _ := strconv.ParseFloat(s, 64); n > 1 {
				return false
			}
		}
		return true
	case strings.HasPrefix(v, "inset("):
		if len(nums) == 0 {
			return false
		}
		n, _ := strconv.ParseFloat(nums[0], 64)
		return n >= 50 && strings.Contains(v, "%")
	case strings.HasPrefix(v, "circle("), strings.HasPrefix(v, "ellipse("):
		if len(nums) == 0 {
			return false
		}
		n, _ := strconv.ParseFloat(nums[0], 64)
		return n <= 1
	}
	return false
}

// scaledAway covers transform: scale(0) and friends, the scale property
// and zoom: anything drawn at under a tenth of its size.
func scaledAway(v string) bool {
	if v == "" {
		return false
	}
	if n, _, ok := cssNumber(v); ok {
		return n < 0.1
	}
	i := strings.Index(v, "scale")
	if i < 0 {
		return false
	}
	rest := v[i:]
	if end := strings.IndexByte(rest, ')'); end > 0 {
		rest = rest[:end]
	}
	for _, s := range numbers.FindAllString(rest[strings.IndexByte(rest, '(')+1:], -1) {
		if n, _ := strconv.ParseFloat(s, 64); n < 0.1 && n > -0.1 {
			return true
		}
	}
	return false
}

// hiddenRule is one compound selector a stylesheet hides: an element
// matches when it has the tag (if any), the id (if any), every class
// and every attribute test.
type hiddenRule struct {
	tag, id string
	classes []string
	attrs   []attrTest
}

type attrTest struct{ name, op, value string }

// hiddenRules reads the <style> blocks for rules that hide what they
// select. Of a selector with combinators only the last compound is
// used, so "div.wrap > span.x" hides every span.x: wider than a browser
// would, on purpose.
func hiddenRules(doc string) []hiddenRule {
	var out []hiddenRule
	for _, block := range styleBlock.FindAllStringSubmatch(doc, -1) {
		for _, rule := range topLevelRules(cleanCSS(block[1])) {
			if !declHides(declarations(rule[1])) {
				continue
			}
			for sel := range strings.SplitSeq(rule[0], ",") {
				if r, ok := parseCompound(lastCompound(sel)); ok {
					out = append(out, r)
				}
			}
		}
	}
	return out
}

// topLevelRules splits a stylesheet into its plain rules as
// (selector, declarations) pairs. Everything inside an at-rule block
// (@media, @supports, @container, @font-face...) is skipped: its rules
// apply only under a condition this reader cannot evaluate, and print or
// narrow-screen rules would otherwise hide a mail from everyone.
func topLevelRules(css string) [][2]string {
	var out [][2]string
	for {
		for loc := atStatement.FindStringIndex(css); loc != nil; loc = atStatement.FindStringIndex(css) {
			css = css[loc[1]:]
		}
		open := strings.IndexByte(css, '{')
		if open < 0 {
			return out
		}
		prelude := strings.TrimSpace(css[:open])
		depth, end := 1, -1
		for i := open + 1; i < len(css) && end < 0; i++ {
			switch css[i] {
			case '{':
				depth++
			case '}':
				if depth--; depth == 0 {
					end = i
				}
			}
		}
		if end < 0 {
			end = len(css)
		}
		if !strings.HasPrefix(prelude, "@") && !strings.Contains(css[open+1:end], "{") {
			out = append(out, [2]string{prelude, css[open+1 : end]})
		}
		if end >= len(css) {
			return out
		}
		css = css[end+1:]
	}
}

// lastCompound is the part of a selector that names the element itself:
// what follows the last combinator outside brackets.
func lastCompound(sel string) string {
	sel = strings.TrimSpace(sel)
	depth, start := 0, 0
	for i, r := range sel {
		switch r {
		case '[', '(':
			depth++
		case ']', ')':
			depth--
		case ' ', '>', '+', '~', '\t', '\n':
			if depth == 0 {
				start = i + 1
			}
		}
	}
	return sel[start:]
}

var (
	compoundPart = regexp.MustCompile(`^(?:([.#]?)([\w-]+|\*)|\[\s*([\w-]+)\s*(?:([~|^$*]?=)\s*("[^"]*"|'[^']*'|[^\]\s]*)\s*[is]?\s*)?\]|(::?)([\w-]+)(\([^)]*\))?)`)
	// statePseudo are pseudo-classes that hold only while the reader is
	// doing something, and pseudo-elements: such a rule hides nothing a
	// reader starts out seeing, or styles text that is not the element's.
	statePseudo = map[string]bool{
		"hover": true, "focus": true, "active": true, "visited": true, "focus-within": true, "focus-visible": true,
		"target": true, "checked": true, "disabled": true, "before": true, "after": true, "first-line": true,
		"first-letter": true, "selection": true, "placeholder": true, "marker": true,
	}
)

// parseCompound reads one compound selector. Structural pseudo-classes
// (:not, :nth-child and the like) are dropped, which widens the match.
func parseCompound(s string) (hiddenRule, bool) {
	var r hiddenRule
	if s == "" {
		return r, false
	}
	for s != "" {
		m := compoundPart.FindStringSubmatch(s)
		if m == nil || m[0] == "" {
			return r, false
		}
		s = s[len(m[0]):]
		name := strings.ToLower(m[2])
		switch {
		case m[6] != "":
			if m[6] == "::" || statePseudo[strings.ToLower(m[7])] {
				return r, false
			}
		case m[3] != "":
			r.attrs = append(r.attrs, attrTest{name: strings.ToLower(m[3]), op: m[4], value: strings.Trim(m[5], `"'`)})
		case m[1] == ".":
			r.classes = append(r.classes, name)
		case m[1] == "#":
			r.id = name
		case name != "*":
			r.tag = name
		}
	}
	return r, true
}

func (r hiddenRule) matches(tok html.Token) bool {
	if r.tag != "" && r.tag != tok.Data {
		return false
	}
	if r.id != "" && r.id != strings.ToLower(strings.TrimSpace(attr(tok, "id"))) {
		return false
	}
	if len(r.classes) > 0 {
		have := strings.Fields(strings.ToLower(attr(tok, "class")))
		for _, c := range r.classes {
			found := false
			for _, h := range have {
				found = found || h == c
			}
			if !found {
				return false
			}
		}
	}
	for _, t := range r.attrs {
		if !t.matches(tok) {
			return false
		}
	}
	return true
}

func (t attrTest) matches(tok html.Token) bool {
	if !hasAttr(tok, t.name) {
		return false
	}
	have, want := strings.ToLower(attr(tok, t.name)), strings.ToLower(t.value)
	switch t.op {
	case "":
		return true
	case "=":
		return have == want
	case "~=":
		for w := range strings.FieldsSeq(have) {
			if w == want {
				return true
			}
		}
		return false
	case "^=":
		return want != "" && strings.HasPrefix(have, want)
	case "$=":
		return want != "" && strings.HasSuffix(have, want)
	case "*=":
		return want != "" && strings.Contains(have, want)
	case "|=":
		return have == want || strings.HasPrefix(have, want+"-")
	}
	return false
}
