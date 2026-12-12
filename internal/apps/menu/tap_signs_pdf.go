package menu

import (
	"bytes"
	"embed"
	"fmt"
	"io"
	"strings"

	"github.com/go-pdf/fpdf"
)

// Drawing the tap signs, matched to within a hundredth of an inch to the
// first set, which was printed from HTML and hung before this existed, so a
// sign printed here sits beside those without standing out.
//
// 4in squares, four to a Letter sheet in a 2x2 grid,
// with an eighth of an inch between them to cut on. Each is a dark ground,
// near-black fading to forest at the foot, with the name in tall narrow
// capitals across the top, the venue's mark below it, and the corner in mono.
//
// The name is one size on every sign, so the wall reads as a set. A long name
// wraps rather than shrinks, and only shrinks when even three lines will not
// hold it.

//go:embed fonts/ArchivoNarrow-Bold.ttf fonts/IBMPlexMono-Medium.ttf
var tapSignFonts embed.FS

const (
	signNameFont   = "tap-sign-name"
	signCornerFont = "tap-sign-corner"
	signMarkImage  = "tap-sign-mark"
)

// Geometry, in points.
const (
	signSide   = 288.0 // 4in
	signGap    = 9.0
	signGridW  = 2*signSide + signGap
	signLeft   = (pageW - signGridW) / 2
	signTop    = (pageH - signGridW) / 2
	signPerPg  = 4
	signInset  = 13.0 // the name's side margins
	signNameY  = 20.6 // top of the name block
	signNamePt = 38.0
	signNameEm = 0.01 // letterspacing, as the first printed set had it
	signNameLH = 0.92 // line height, in ems
	signMinPt  = 20.0
	signLines  = 3
	signMarkH  = 140.0
	signMarkY  = 16.0 // the mark's foot above the sign's foot
	signCorPt  = 18.0
	signCorIn  = 14.0 // the corner's right and bottom margin

	blankInset = 11.5
	blankNameH = 72.0
	blankBoxW  = 72.0
	blankBoxH  = 36.0
	blankBoxPt = 14.0
)

// Orbit's ink, forest and paper.
var (
	signInk    = rgb{23, 26, 20}
	signForest = rgb{28, 61, 27}
	signPaper  = rgb{246, 242, 231}
	signWhite  = rgb{255, 255, 255}
)

// RenderTapSigns writes the signs. mark is a PNG of the venue's mark; without
// one the signs go out without it rather than not at all.
func RenderTapSigns(signs []TapSign, mark []byte, out io.Writer) error {
	pdf := fpdf.NewCustom(&fpdf.InitType{UnitStr: "pt", Size: fpdf.SizeType{Wd: pageW, Ht: pageH}})
	pdf.SetAutoPageBreak(false, 0)
	pdf.SetMargins(0, 0, 0)
	if err := loadTapSignFonts(pdf); err != nil {
		return err
	}
	aspect := registerSignMark(pdf, mark)

	for i, s := range signs {
		if i%signPerPg == 0 {
			pdf.AddPage()
		}
		slot := i % signPerPg
		x := signLeft + float64(slot%2)*(signSide+signGap)
		y := signTop + float64(slot/2)*(signSide+signGap)
		drawTapSign(pdf, x, y, s, aspect)
	}

	if err := pdf.Error(); err != nil {
		return fmt.Errorf("composing tap signs: %w", err)
	}
	if err := pdf.Output(out); err != nil {
		return fmt.Errorf("writing tap signs pdf: %w", err)
	}
	return nil
}

func drawTapSign(pdf *fpdf.Fpdf, x, y float64, s TapSign, markAspect float64) {
	// One shape for the whole ground. The fade starts a third of the way down
	// (its vector runs up from the foot, so 0.65 is 35% from the top) and the
	// ink holds above it, so the name sits on ink. A solid square under a
	// shorter gradient left a hairline where the two edges disagreed.
	pdf.LinearGradient(x, y, signSide, signSide,
		signInk[0], signInk[1], signInk[2], signForest[0], signForest[1], signForest[2],
		0, 0.65, 0, 0)

	if markAspect > 0 {
		w := signMarkH * markAspect
		pdf.ImageOptions(signMarkImage, x+(signSide-w)/2, y+signSide-signMarkY-signMarkH,
			w, signMarkH, false, fpdf.ImageOptions{ImageType: "PNG"}, 0, "")
	}
	if s.Blank {
		drawBlankFields(pdf, x, y)
		return
	}
	drawSignName(pdf, x, y, s.Name)
	if s.Corner != "" {
		setText(pdf, signPaper)
		pdf.SetFont(signCornerFont, "", signCorPt)
		rightText(pdf, x+signSide-signCorIn, y+signSide-signCorIn-signCorPt*0.18, s.Corner)
	}
}

// drawSignName sets the name in capitals, centred, one line under another.
func drawSignName(pdf *fpdf.Fpdf, x, y float64, name string) {
	width := signSide - 2*signInset
	size, lines := fitSignName(pdf, strings.ToUpper(name), width)
	setText(pdf, signPaper)
	pdf.SetFont(signNameFont, "", size)
	base := y + signNameY + size*capHeight
	for _, l := range lines {
		drawSpacedCentre(pdf, x+signSide/2, base, l, signNameEm, size)
		base += size * signNameLH
	}
}

// fitSignName wraps the name at the house size, and steps the size down only
// when it runs past three lines or a single word is wider than the sign.
func fitSignName(pdf *fpdf.Fpdf, name string, width float64) (float64, []string) {
	for size := signNamePt; ; size-- {
		pdf.SetFont(signNameFont, "", size)
		lines := wrapText(pdf, name, width)
		fits := len(lines) <= signLines
		for _, l := range lines {
			fits = fits && spacedWidth(pdf, l, signNameEm, size) <= width
		}
		if fits || size <= signMinPt {
			return size, lines
		}
	}
}

// drawBlankFields is the write-in sign's white strip for a name, like the
// stickers staff put over an old sign, and a box for the size with "oz"
// already in it. Laminated, a dry-erase marker writes on both and wipes off.
func drawBlankFields(pdf *fpdf.Fpdf, x, y float64) {
	setFill(pdf, signWhite)
	pdf.RoundedRect(x+blankInset, y+blankInset, signSide-2*blankInset, blankNameH, 4, "1234", "F")
	bx := x + signSide - blankInset - blankBoxW
	by := y + signSide - blankInset - blankBoxH
	pdf.RoundedRect(bx, by, blankBoxW, blankBoxH, 4, "1234", "F")
	setText(pdf, signInk)
	pdf.SetFont(signCornerFont, "", blankBoxPt)
	rightText(pdf, bx+blankBoxW-6, capCentredBaseline(by, blankBoxH, blankBoxPt), "oz")
}

func loadTapSignFonts(pdf *fpdf.Fpdf) error {
	for name, file := range map[string]string{
		signNameFont:   "fonts/ArchivoNarrow-Bold.ttf",
		signCornerFont: "fonts/IBMPlexMono-Medium.ttf",
	} {
		raw, err := tapSignFonts.ReadFile(file)
		if err != nil {
			return fmt.Errorf("reading tap sign font %s: %w", file, err)
		}
		pdf.AddUTF8FontFromBytes(name, "", raw)
	}
	return pdf.Error()
}

// registerSignMark embeds the mark once and returns its width over height,
// or zero when there is none or it will not decode: a bad image is not worth
// losing the signs over.
func registerSignMark(pdf *fpdf.Fpdf, mark []byte) float64 {
	if len(mark) == 0 {
		return 0
	}
	info := pdf.RegisterImageOptionsReader(signMarkImage,
		fpdf.ImageOptions{ImageType: "PNG"}, bytes.NewReader(mark))
	if pdf.Error() != nil || info == nil || info.Height() == 0 {
		pdf.ClearError()
		return 0
	}
	return info.Width() / info.Height()
}
