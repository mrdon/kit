package email

// Walking a message's HTML for the text a mail client would display.

import (
	"strings"

	"golang.org/x/net/html"
)

// neverShown are elements whose content is not text on the page. The
// frame fallbacks are here because every mail client that renders HTML
// leaves them out.
var neverShown = map[string]bool{
	"script": true, "style": true, "head": true, "title": true, "template": true, "noscript": true,
	"noframes": true, "noembed": true, "iframe": true, "object": true, "svg": true, "math": true,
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

// frame is one open element that is being shown, and whether it paints
// a background of its own.
type frame struct {
	name  string
	shade shade
}

// walker keeps the text of the elements a mail client would display.
type walker struct {
	hidden   []hiddenRule
	keepAll  bool // keep elements the mail hides; set for the fallback reading
	out      strings.Builder
	skipping []string // open elements inside a hidden one, outermost first
	open     []frame
}

// htmlVisibleText walks the HTML and keeps the text of elements a mail
// client would display.
func htmlVisibleText(doc string) string { return walkHTML(doc, false) }

// walkHTML is htmlVisibleText; keepAll leaves hidden elements in, for
// telling whether stripping took most of a message.
func walkHTML(doc string, keepAll bool) string {
	w := &walker{hidden: hiddenRules(doc), keepAll: keepAll}
	z := html.NewTokenizer(strings.NewReader(doc))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return w.out.String()
		case html.TextToken:
			if len(w.skipping) == 0 {
				w.out.WriteString(z.Token().Data)
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			w.start(z.Token())
		case html.EndTagToken:
			w.end(z.Token().Data)
		case html.CommentToken, html.DoctypeToken:
			// Never shown.
		}
	}
}

func (w *walker) start(tok html.Token) {
	switch {
	case voidElements[tok.Data]:
	case len(w.skipping) > 0:
		w.skipping = append(w.skipping, tok.Data)
		return
	case neverShown[tok.Data] || w.hides(tok):
		w.skipping = []string{tok.Data}
		return
	default:
		w.open = append(w.open, frame{name: tok.Data, shade: ownShade(tok)})
	}
	if blockElements[tok.Data] {
		w.out.WriteByte('\n')
	}
}

func (w *walker) end(name string) {
	if len(w.skipping) > 0 {
		w.skipping = closeSkipped(w.skipping, name)
		return
	}
	for i := len(w.open) - 1; i >= 0; i-- {
		if w.open[i].name == name {
			w.open = w.open[:i]
			break
		}
	}
	if blockElements[name] {
		w.out.WriteByte('\n')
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

// onLight reports whether text here sits on a light background: the
// nearest one painted by an open element, or the page's white.
func (w *walker) onLight() bool {
	for i := len(w.open) - 1; i >= 0; i-- {
		if w.open[i].shade != shadeNone {
			return w.open[i].shade == shadeLight
		}
	}
	return true
}

// hides reports whether an element is one its reader does not see.
func (w *walker) hides(tok html.Token) bool {
	if w.keepAll {
		return false
	}
	if tok.Data == "dialog" && !hasAttr(tok, "open") {
		return true
	}
	if tok.Data == "input" && strings.EqualFold(attr(tok, "type"), "hidden") {
		return true
	}
	if hasAttr(tok, "hidden") {
		return true
	}
	for _, r := range w.hidden {
		if r.matches(tok) {
			return true
		}
	}
	decl := declarations(attr(tok, "style"))
	if declHides(decl) {
		return true
	}
	// Text the colour of the paper. The colour may be the element's own
	// or come from <font color>; the paper is its own background or the
	// nearest one behind it.
	ink := decl["color"]
	if ink == "" && tok.Data == "font" {
		ink = strings.ToLower(strings.TrimSpace(attr(tok, "color")))
	}
	if ink == "" || shadeOf(ink) != shadeLight || !nearWhite(ink) {
		return false
	}
	if own := ownShade(tok); own != shadeNone {
		return own == shadeLight
	}
	return w.onLight()
}

func attr(tok html.Token, key string) string {
	for _, a := range tok.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func hasAttr(tok html.Token, key string) bool {
	for _, a := range tok.Attr {
		if strings.EqualFold(a.Key, key) {
			return true
		}
	}
	return false
}

// ownShade is the background an element paints itself, from its style
// or its bgcolor attribute.
func ownShade(tok html.Token) shade {
	decl := declarations(attr(tok, "style"))
	for _, k := range []string{"background-color", "background"} {
		if v := decl[k]; v != "" {
			return shadeOf(v)
		}
	}
	if v := strings.ToLower(strings.TrimSpace(attr(tok, "bgcolor"))); v != "" {
		return shadeOf(v)
	}
	return shadeNone
}
