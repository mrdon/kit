package menu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Tap signs: the square cards on the wall above each tap.
//
// Each carries the beer's name, large, across the top where the tap handle
// cannot hide it, and in the bottom right corner what to pour it into. The
// corner is one of three things:
//
//   - blank: a pint glass, which needs no note. Also the sodas, which
//     Untappd lists at 12oz but which pour into a 16oz soda glass.
//   - the size alone ("12oz"): a short pour in an ordinary glass.
//   - the size and a T ("9oz T"): a pour in a tulip.
//
// The default follows the size Untappd already gives us: a draft pour under
// 16oz goes in a tulip, anything else is blank. Only the exceptions are
// stored, by beer name, and setting a beer back to what its size says drops
// its mark, so a beer whose size changes is not stuck on an old answer.
//
// Nothing else about a sign is stored. Which signs to print, and what each
// one says, travel in the request: the bar picks the taps that changed, and
// may shorten a long Untappd name ("2026 Barrel Aged Tsar Bomba") to what
// fits on a card, without that edit leaking onto the board.

// TapSign is one card to print. A blank one has a white strip for a name and
// a white box for the size, for a beer that goes on before its printed sign.
type TapSign struct {
	Name   string `json:"name"`
	Corner string `json:"corner"`
	Blank  bool   `json:"blank,omitempty"`
}

// The three things a sign's corner can say.
const (
	cornerBlank = "blank"
	cornerSize  = "size"
	cornerTulip = "tulip"
)

func validCorner(c string) bool {
	return c == cornerBlank || c == cornerSize || c == cornerTulip
}

// tapSignTap is one tap as the picker shows it: the name to print, which of
// the three its corner is and whether that was set by hand, and the text.
type tapSignTap struct {
	Name   string `json:"name"`
	Size   string `json:"size"`
	Glass  string `json:"glass"`
	Marked bool   `json:"marked"`
	Corner string `json:"corner"`
}

// draftSizeRe is a draft pour's size as the board stores it ("9oz"). A
// packaged pour keeps its whole label ("12 oz can") and never matches.
var draftSizeRe = regexp.MustCompile(`^\d+(\.\d+)?oz$`)

// cornerBySize is the default: a draft pour under a pint goes in a tulip,
// and anything else needs no note.
func cornerBySize(size string) string {
	size = strings.ToLower(strings.Join(strings.Fields(size), ""))
	if !draftSizeRe.MatchString(size) {
		return cornerBlank
	}
	oz, err := strconv.ParseFloat(strings.TrimSuffix(size, "oz"), 64)
	if err == nil && oz < 16 {
		return cornerTulip
	}
	return cornerBlank
}

// tapSignCorner is the corner's text for a size and a choice.
func tapSignCorner(size, glass string) string {
	size = strings.Join(strings.Fields(size), "")
	switch {
	case size == "" || glass == cornerBlank:
		return ""
	case glass == cornerTulip:
		return size + " T"
	default:
		return size
	}
}

// tapSignTaps lists the board's taps in board order, each with its corner.
func tapSignTaps(b *Board, marks map[string]string) []tapSignTap {
	keyed := make(map[string]string, len(marks))
	for name, glass := range marks {
		keyed[nameKey(name)] = glass
	}
	out := make([]tapSignTap, 0, len(b.Taps))
	for _, t := range b.Taps {
		glass, marked := keyed[nameKey(t.Name)]
		if !marked {
			glass = cornerBySize(t.Size)
		}
		out = append(out, tapSignTap{
			Name:   t.Name,
			Size:   t.Size,
			Glass:  glass,
			Marked: marked,
			Corner: tapSignCorner(t.Size, glass),
		})
	}
	return out
}

// setCornerMark records a beer's corner. When that is what its size already
// says, any mark is dropped instead of stored.
func setCornerMark(marks map[string]string, name, size, glass string) map[string]string {
	out := make(map[string]string, len(marks)+1)
	for n, g := range marks {
		if nameKey(n) != nameKey(name) {
			out[n] = g
		}
	}
	if glass != cornerBySize(size) {
		out[strings.Join(strings.Fields(name), " ")] = glass
	}
	return out
}

// decodeCornerMarks reads the stored marks. The first build stored a bool,
// tulip or not, before "the size alone" existed: true is a tulip, and false
// printed nothing, so it reads as blank.
func decodeCornerMarks(raw []byte) (map[string]string, error) {
	var stored map[string]json.RawMessage
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	marks := make(map[string]string, len(stored))
	for name, v := range stored {
		var glass string
		var tulip bool
		switch {
		case json.Unmarshal(v, &glass) == nil && validCorner(glass):
			marks[name] = glass
		case json.Unmarshal(v, &tulip) == nil && tulip:
			marks[name] = cornerTulip
		case json.Unmarshal(v, &tulip) == nil:
			marks[name] = cornerBlank
		}
	}
	return marks, nil
}

// LoadCornerMarks reads the workspace's exceptions. None stored is none.
func LoadCornerMarks(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (map[string]string, error) {
	const q = `SELECT marks FROM app_menu_tulips WHERE tenant_id = $1`
	var raw []byte
	err := pool.QueryRow(ctx, q, tenantID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading tap sign corners: %w", err)
	}
	marks, err := decodeCornerMarks(raw)
	if err != nil {
		return nil, fmt.Errorf("decoding tap sign corners: %w", err)
	}
	return marks, nil
}

// SaveCornerMarks replaces the workspace's exceptions.
func SaveCornerMarks(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, marks map[string]string) error {
	raw, err := json.Marshal(marks)
	if err != nil {
		return fmt.Errorf("encoding tap sign corners: %w", err)
	}
	const q = `INSERT INTO app_menu_tulips (tenant_id, marks)
	           VALUES ($1, $2)
	           ON CONFLICT (tenant_id) DO UPDATE
	             SET marks = EXCLUDED.marks, updated_at = NOW()`
	if _, err := pool.Exec(ctx, q, tenantID, raw); err != nil {
		return fmt.Errorf("saving tap sign corners: %w", err)
	}
	return nil
}

// Limits on one print run. A whole tap wall is a few dozen signs; anything
// past these is a mistake or a scraper, not a bartender.
const (
	maxTapSigns      = 48
	maxTapSignBlanks = 8
	maxTapSignName   = 60
	maxTapSignCorner = 12
)

// parseTapSigns builds the print run from the request's parallel name and
// corner lists, then the blanks. Names are required; a missing corner is an
// empty one.
func parseTapSigns(names, corners []string, blanks int) ([]TapSign, error) {
	var out []TapSign
	for i, n := range names {
		n = strings.Join(strings.Fields(n), " ")
		if n == "" {
			continue
		}
		var c string
		if i < len(corners) {
			c = strings.Join(strings.Fields(corners[i]), " ")
		}
		if len([]rune(n)) > maxTapSignName || len([]rune(c)) > maxTapSignCorner {
			return nil, fmt.Errorf("%q is too long for a sign", n)
		}
		out = append(out, TapSign{Name: n, Corner: c})
	}
	if blanks < 0 || blanks > maxTapSignBlanks {
		return nil, fmt.Errorf("blank signs must be between 0 and %d", maxTapSignBlanks)
	}
	for range blanks {
		out = append(out, TapSign{Blank: true})
	}
	switch {
	case len(out) == 0:
		return nil, errors.New("pick at least one sign")
	case len(out) > maxTapSigns:
		return nil, fmt.Errorf("at most %d signs at a time", maxTapSigns)
	}
	return out, nil
}
