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
		return htmlOrFallback(htmlBody, plain)
	}
	return tidyVisible(plain)
}

// hiddenTextNote tells the model that a message was not filtered, so it
// reads what follows with the care it owes unfiltered mail.
// fallbackMin is the least unstripped text for which the 80% rule applies;
// a few words of mail with most of it hidden is hidden text, not a misread.
const fallbackMin = 120

const hiddenTextNote = "[Note: hidden-text removal was not applied to this message, because it would have removed most of its text. It may contain text a reader does not see.]\n"

// htmlOrFallback strips hidden text from the HTML part. If that takes
// away more than 80% of what the part holds, the reading is more likely
// wrong than the mail (a stylesheet this reader misjudged), so the
// text/plain part is used if there is one, else the unstripped text,
// and a note says so.
func htmlOrFallback(htmlBody, plain string) string {
	stripped := tidyVisible(htmlVisibleText(htmlBody))
	all := tidyVisible(walkHTML(htmlBody, true))
	if len(all) < fallbackMin || len(stripped)*5 >= len(all) {
		return stripped
	}
	if p := tidyVisible(plain); p != "" {
		return hiddenTextNote + p
	}
	return hiddenTextNote + all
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

// blankRunes are characters outside the format class that still draw
// nothing: Hangul and Khmer fillers, the Mongolian vowel separator, the
// combining grapheme joiner and the blank Braille cell.
var blankRunes = map[rune]bool{
	'\u034f': true, '\u115f': true, '\u1160': true, '\u17b4': true, '\u17b5': true,
	'\u180e': true, '\u2800': true, '\u3164': true, '\uffa0': true,
}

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
		case unicode.Is(unicode.Cf, r), unicode.IsControl(r), blankRunes[r]:
			return -1
		case r >= 0xFE00 && r <= 0xFE0F, r >= 0xE0100 && r <= 0xE01EF:
			return -1 // variation selectors: no width, and room to hide bytes in
		case unicode.Is(unicode.Zs, r):
			return ' '
		}
		return r
	}, s)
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
