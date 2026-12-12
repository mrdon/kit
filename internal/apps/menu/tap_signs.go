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
// cannot hide it, and in the bottom right corner the pour size and a T when
// the beer pours in a tulip. A pint glass needs no note, so a beer that does
// not go in a tulip has an empty corner.
//
// Whether a beer goes in a tulip follows its size, which Untappd already
// gives us: a draft pour under 16oz does. Only the exceptions are stored, by
// beer name: a 16oz pour served in a tulip, or a soda Untappd lists at 12oz
// that goes into a pint glass. Turning a beer back to what its size says
// drops its mark, so a beer whose size changes is not stuck on an old answer.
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

// tapSignTap is one tap as the picker shows it: the name to print, whether it
// goes in a tulip and whether that was set by hand, and what its corner says.
type tapSignTap struct {
	Name   string `json:"name"`
	Size   string `json:"size"`
	Tulip  bool   `json:"tulip"`
	Marked bool   `json:"marked"`
	Corner string `json:"corner"`
}

// draftSizeRe is a draft pour's size as the board stores it ("9oz"). A
// packaged pour keeps its whole label ("12 oz can") and never matches.
var draftSizeRe = regexp.MustCompile(`^\d+(\.\d+)?oz$`)

// tulipBySize is the default: a draft pour under a pint goes in a tulip.
func tulipBySize(size string) bool {
	size = strings.ToLower(strings.Join(strings.Fields(size), ""))
	if !draftSizeRe.MatchString(size) {
		return false
	}
	oz, err := strconv.ParseFloat(strings.TrimSuffix(size, "oz"), 64)
	return err == nil && oz < 16
}

// tapSignCorner is what the corner says: the size and a T for a tulip pour,
// nothing for a pint glass or a beer with no size.
func tapSignCorner(size string, tulip bool) string {
	size = strings.Join(strings.Fields(size), "")
	if !tulip || size == "" {
		return ""
	}
	return size + " T"
}

// tapSignTaps lists the board's taps in board order, each with its corner.
func tapSignTaps(b *Board, marks map[string]bool) []tapSignTap {
	keyed := tulipMarkKeys(marks)
	out := make([]tapSignTap, 0, len(b.Taps))
	for _, t := range b.Taps {
		tulip, marked := keyed[nameKey(t.Name)]
		if !marked {
			tulip = tulipBySize(t.Size)
		}
		out = append(out, tapSignTap{
			Name:   t.Name,
			Size:   t.Size,
			Tulip:  tulip,
			Marked: marked,
			Corner: tapSignCorner(t.Size, tulip),
		})
	}
	return out
}

func tulipMarkKeys(marks map[string]bool) map[string]bool {
	out := make(map[string]bool, len(marks))
	for name, on := range marks {
		out[nameKey(name)] = on
	}
	return out
}

// setTulipMark records whether a beer goes in a tulip. When that is what its
// size already says, any mark is dropped instead of stored.
func setTulipMark(marks map[string]bool, name, size string, tulip bool) map[string]bool {
	out := make(map[string]bool, len(marks)+1)
	for n, on := range marks {
		if nameKey(n) != nameKey(name) {
			out[n] = on
		}
	}
	if tulip != tulipBySize(size) {
		out[strings.Join(strings.Fields(name), " ")] = tulip
	}
	return out
}

// LoadTulipMarks reads the workspace's exceptions. None stored is none.
func LoadTulipMarks(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (map[string]bool, error) {
	const q = `SELECT marks FROM app_menu_tulips WHERE tenant_id = $1`
	var raw []byte
	err := pool.QueryRow(ctx, q, tenantID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading tulip marks: %w", err)
	}
	marks := map[string]bool{}
	if err := json.Unmarshal(raw, &marks); err != nil {
		return nil, fmt.Errorf("decoding tulip marks: %w", err)
	}
	if marks == nil {
		marks = map[string]bool{}
	}
	return marks, nil
}

// SaveTulipMarks replaces the workspace's exceptions.
func SaveTulipMarks(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, marks map[string]bool) error {
	raw, err := json.Marshal(marks)
	if err != nil {
		return fmt.Errorf("encoding tulip marks: %w", err)
	}
	const q = `INSERT INTO app_menu_tulips (tenant_id, marks)
	           VALUES ($1, $2)
	           ON CONFLICT (tenant_id) DO UPDATE
	             SET marks = EXCLUDED.marks, updated_at = NOW()`
	if _, err := pool.Exec(ctx, q, tenantID, raw); err != nil {
		return fmt.Errorf("saving tulip marks: %w", err)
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
