package email

// What a person would actually see of a message. Mail read by a named
// agent goes through here first: text an email hides from its reader
// (comments, zero-size or undisplayed elements, zero-width characters) is
// a known way to slip instructions to a model, and has no honest use.

import (
	"bytes"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html"
)

// visibleText returns the readable body of a raw message with hidden
// text removed. Where the message has an HTML part that is what a mail
// client shows, so it wins over the plain-text alternative, which a
// sender can fill with anything knowing the reader will never see it.
func visibleText(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	plain, htmlBody, ok := textParts(raw)
	if !ok {
		return tidyVisible(fallbackBody(raw))
	}
	if strings.TrimSpace(htmlBody) != "" {
		return tidyVisible(htmlVisibleText(htmlBody))
	}
	return tidyVisible(plain)
}

// textParts returns the inline text/plain and text/html bodies.
func textParts(raw []byte) (plain, htmlBody string, ok bool) {
	mr, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		return "", "", false
	}
	defer mr.Close()
	var p, h strings.Builder
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) || err != nil {
			break
		}
		ih, isInline := part.Header.(*mail.InlineHeader)
		if !isInline {
			continue
		}
		ct, _, _ := ih.ContentType()
		body, err := io.ReadAll(part.Body)
		if err != nil {
			continue
		}
		switch ct {
		case "text/plain":
			p.Write(body)
			p.WriteByte('\n')
		case "text/html":
			h.Write(body)
			h.WriteByte('\n')
		}
	}
	return p.String(), h.String(), true
}

var blankRuns = regexp.MustCompile(`\n{3,}`)

// tidyVisible drops characters that take no space on screen and squeezes
// the whitespace left behind.
func tidyVisible(s string) string {
	s = StripInvisible(s)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(collapseSpaces(l))
	}
	return strings.TrimSpace(blankRuns.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

func collapseSpaces(s string) string { return strings.Join(strings.Fields(s), " ") }

// StripInvisible removes characters a reader cannot see: the Unicode
// format class (zero-width spaces and joiners, direction overrides, the
// byte-order mark, soft hyphens, and the "tag" block used to smuggle
// ASCII) and control characters other than newline and tab.
func StripInvisible(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r':
			return -1
		case unicode.Is(unicode.Cf, r), unicode.IsControl(r), r == '\u180e', r == '\u115f', r == '\u1160', r == '\u3164':
			return -1
		case unicode.Is(unicode.Zs, r):
			return ' '
		}
		return r
	}, s)
}

// neverShown are elements whose content is not text on the page.
var neverShown = map[string]bool{
	"script": true, "style": true, "head": true, "title": true, "template": true, "noscript": true,
}

// voidElements have no end tag, so they never open a skipped region.
var voidElements = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true,
	"input": true, "link": true, "meta": true, "param": true, "source": true, "track": true, "wbr": true,
}

var blockElements = map[string]bool{
	"p": true, "div": true, "br": true, "li": true, "tr": true, "table": true, "ul": true, "ol": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "blockquote": true, "hr": true,
	"section": true, "article": true, "header": true, "footer": true, "pre": true,
}

// htmlVisibleText walks the HTML and keeps the text of elements a mail
// client would display.
func htmlVisibleText(doc string) string {
	hidden := hiddenSelectors(doc)
	z := html.NewTokenizer(strings.NewReader(doc))
	var out strings.Builder
	var skipping []string // open elements inside a hidden one, outermost first
	for {
		switch z.Next() {
		case html.ErrorToken:
			return out.String()
		case html.TextToken:
			if len(skipping) == 0 {
				out.WriteString(z.Token().Data)
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			switch {
			case voidElements[tok.Data]:
			case len(skipping) > 0:
				skipping = append(skipping, tok.Data)
			case neverShown[tok.Data] || hidden.matches(tok):
				skipping = []string{tok.Data}
			}
			if len(skipping) == 0 && blockElements[tok.Data] {
				out.WriteByte('\n')
			}
		case html.EndTagToken:
			name := z.Token().Data
			if len(skipping) > 0 {
				skipping = closeSkipped(skipping, name)
			} else if blockElements[name] {
				out.WriteByte('\n')
			}
		case html.CommentToken, html.DoctypeToken:
			// Never shown.
		}
	}
}

// closeSkipped pops the skipped stack to the element an end tag closes.
// An end tag for something not on the stack is ignored, and unclosed
// inner elements (a <p> or <li> with no end tag) are closed with their
// parent, so a hidden block ends where it ends in a browser.
func closeSkipped(stack []string, name string) []string {
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i] == name {
			return stack[:i]
		}
	}
	return stack
}

// hiddenSet is the classes and ids a message's own stylesheet hides.
type hiddenSet struct{ classes, ids map[string]bool }

var (
	cssRule     = regexp.MustCompile(`(?s)([^{}]+)\{([^{}]*)\}`)
	styleBlock  = regexp.MustCompile(`(?is)<style[^>]*>(.*?)</style>`)
	lastSimple  = regexp.MustCompile(`([.#])([\w-]+)\s*$`)
	cssComments = regexp.MustCompile(`(?s)/\*.*?\*/`)
)

// hiddenSelectors reads the <style> blocks for rules that hide a class
// or an id. It understands simple selectors only; anything cleverer is
// not evaluated (see the package's tests for what is covered).
func hiddenSelectors(doc string) hiddenSet {
	h := hiddenSet{classes: map[string]bool{}, ids: map[string]bool{}}
	for _, block := range styleBlock.FindAllStringSubmatch(doc, -1) {
		css := cssComments.ReplaceAllString(block[1], "")
		for _, rule := range cssRule.FindAllStringSubmatch(css, -1) {
			if !styleHides(rule[2]) {
				continue
			}
			for sel := range strings.SplitSeq(rule[1], ",") {
				m := lastSimple.FindStringSubmatch(strings.TrimSpace(sel))
				if m == nil {
					continue
				}
				if m[1] == "." {
					h.classes[strings.ToLower(m[2])] = true
				} else {
					h.ids[strings.ToLower(m[2])] = true
				}
			}
		}
	}
	return h
}

func (h hiddenSet) matches(tok html.Token) bool {
	for _, a := range tok.Attr {
		switch strings.ToLower(a.Key) {
		case "hidden":
			return true
		case "style":
			if styleHides(a.Val) {
				return true
			}
		case "class":
			for c := range strings.FieldsSeq(strings.ToLower(a.Val)) {
				if h.classes[c] {
					return true
				}
			}
		case "id":
			if h.ids[strings.ToLower(strings.TrimSpace(a.Val))] {
				return true
			}
		case "type":
			if tok.Data == "input" && strings.EqualFold(a.Val, "hidden") {
				return true
			}
		}
	}
	return false
}

// styleHides reports whether a CSS declaration block keeps its element
// off the screen: not displayed, invisible, zero-sized, transparent, or
// pushed far off the page.
func styleHides(style string) bool {
	decl := map[string]string{}
	for d := range strings.SplitSeq(strings.ToLower(style), ";") {
		k, v, ok := strings.Cut(d, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(strings.ReplaceAll(v, "!important", ""))
		decl[strings.TrimSpace(k)] = v
	}
	switch {
	case decl["display"] == "none", decl["visibility"] == "hidden", decl["visibility"] == "collapse",
		decl["mso-hide"] == "all", decl["color"] == "transparent":
		return true
	case isZero(decl["font-size"]), isZero(decl["opacity"]), isZero(decl["max-height"]), isZero(decl["max-width"]),
		isZero(decl["line-height"]):
		return true
	case (isZero(decl["height"]) || isZero(decl["width"])) && strings.HasPrefix(decl["overflow"], "hidden"):
		return true
	case decl["color"] != "" && (decl["color"] == decl["background-color"] || decl["color"] == decl["background"]):
		return true
	}
	for _, k := range []string{"text-indent", "left", "top", "margin-left"} {
		if n, ok := cssNumber(decl[k]); ok && n <= -500 {
			return true
		}
	}
	return false
}

var cssNum = regexp.MustCompile(`^(-?\d*\.?\d+)\s*[a-z%]*$`)

func cssNumber(v string) (float64, bool) {
	m := cssNum.FindStringSubmatch(v)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	return n, err == nil
}

func isZero(v string) bool {
	n, ok := cssNumber(v)
	return ok && n == 0
}

// capText cuts s to at most limit bytes on a rune boundary and says how
// much was left out.
func capText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n[cut here: " + strconv.Itoa(len(s)-cut) + " more bytes not shown]"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
