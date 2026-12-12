package menu

import (
	"bytes"
	"strings"
	"testing"
)

func TestTapSignCorner(t *testing.T) {
	cases := []struct {
		size, glass, want string
	}{
		{"9oz", cornerTulip, "9oz T"},
		{"16oz", cornerTulip, "16oz T"},
		{"9 oz", cornerTulip, "9oz T"},
		{"12oz", cornerSize, "12oz"},
		{"16oz", cornerBlank, ""},
		{"12oz", cornerBlank, ""},
		{"", cornerTulip, ""},
	}
	for _, c := range cases {
		if got := tapSignCorner(c.size, c.glass); got != c.want {
			t.Errorf("tapSignCorner(%q, %q) = %q, want %q", c.size, c.glass, got, c.want)
		}
	}
}

func TestCornerBySize(t *testing.T) {
	for size, want := range map[string]string{
		"9oz": cornerTulip, "12oz": cornerTulip, "10oz": cornerTulip,
		"16oz": cornerBlank, "20oz": cornerBlank,
		"12 oz can": cornerBlank, "": cornerBlank, "750ml bottle": cornerBlank,
	} {
		if got := cornerBySize(size); got != want {
			t.Errorf("cornerBySize(%q) = %q, want %q", size, got, want)
		}
	}
}

func TestTapSignTapsMarksOverrideSize(t *testing.T) {
	b := &Board{Taps: []Tap{
		{Name: "Mendacious", Size: "16oz"},     // marked tulip
		{Name: "Newtonian", Size: "16oz"},      // pint
		{Name: "Third  Stage", Size: "9oz"},    // tulip by size
		{Name: "Punch Out Soda", Size: "12oz"}, // marked blank
		{Name: "Short Pour", Size: "12oz"},     // marked size alone
	}}
	got := tapSignTaps(b, map[string]string{
		"mendacious": cornerTulip, "Punch Out Soda": cornerBlank, "Short Pour": cornerSize,
	})
	want := []struct {
		corner string
		marked bool
	}{{"16oz T", true}, {"", false}, {"9oz T", false}, {"", true}, {"12oz", true}}
	for i, w := range want {
		if got[i].Corner != w.corner || got[i].Marked != w.marked {
			t.Errorf("%s = %q marked %v, want %q marked %v",
				got[i].Name, got[i].Corner, got[i].Marked, w.corner, w.marked)
		}
	}
}

func TestSetCornerMarkStoresOnlyExceptions(t *testing.T) {
	marks := setCornerMark(map[string]string{}, "Mendacious", "16oz", cornerTulip)
	if marks["Mendacious"] != cornerTulip {
		t.Fatalf("a 16oz tulip should be stored: %v", marks)
	}
	// Back to what the size says: the mark goes, matched loosely by name.
	marks = setCornerMark(marks, "  mendacious ", "16oz", cornerBlank)
	if len(marks) != 0 {
		t.Errorf("a mark matching the size should be dropped: %v", marks)
	}
	marks = setCornerMark(marks, "Third Stage", "9oz", cornerTulip)
	if len(marks) != 0 {
		t.Errorf("a 9oz tulip is the default and needs no mark: %v", marks)
	}
	marks = setCornerMark(marks, "Short Pour", "12oz", cornerSize)
	if marks["Short Pour"] != cornerSize {
		t.Errorf("a 12oz pour in a plain glass should be stored: %v", marks)
	}
}

func TestDecodeCornerMarksReadsTheFirstBuildsBools(t *testing.T) {
	marks, err := decodeCornerMarks([]byte(`{"Mendacious": true, "Punch Out Soda": false, "Short Pour": "size", "Odd": "glass"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"Mendacious": cornerTulip, "Punch Out Soda": cornerBlank, "Short Pour": cornerSize}
	if len(marks) != len(want) {
		t.Fatalf("got %v, want %v (an unknown value is dropped)", marks, want)
	}
	for k, v := range want {
		if marks[k] != v {
			t.Errorf("%s = %q, want %q", k, marks[k], v)
		}
	}
}

func TestParseTapSigns(t *testing.T) {
	signs, err := parseTapSigns([]string{"Newtonian", " ", "Mendacious"}, []string{"", "", "16oz T"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(signs) != 4 {
		t.Fatalf("got %d signs, want 4 (a blank name is skipped, two write-ins added)", len(signs))
	}
	if signs[1].Name != "Mendacious" || signs[1].Corner != "16oz T" {
		t.Errorf("corner did not stay with its name: %+v", signs[1])
	}
	if !signs[2].Blank || !signs[3].Blank {
		t.Errorf("write-in signs should come last: %+v", signs)
	}

	for _, bad := range []struct {
		names  []string
		blanks int
	}{
		{nil, 0},
		{[]string{"x"}, maxTapSignBlanks + 1},
		{[]string{strings.Repeat("x", maxTapSignName+1)}, 0},
		{make([]string, 0), -1},
	} {
		if _, err := parseTapSigns(bad.names, nil, bad.blanks); err == nil {
			t.Errorf("parseTapSigns(%v, %d) should fail", bad.names, bad.blanks)
		}
	}
	many := make([]string, maxTapSigns+1)
	for i := range many {
		many[i] = "Beer"
	}
	if _, err := parseTapSigns(many, nil, 0); err == nil {
		t.Error("more than a print run's worth of signs should fail")
	}
}

func TestRenderTapSignsPagesOfFour(t *testing.T) {
	signs := []TapSign{
		{Name: "Newtonian"},
		{Name: "2026 Barrel Aged Tsar Bomba", Corner: "9oz T"},
		{Name: "Supercalifragilisticexpialidocious Imperial Stout"},
		{Name: "Mendacious", Corner: "16oz T"},
		{Blank: true},
	}
	var buf bytes.Buffer
	// No mark: the signs still print.
	if err := RenderTapSigns(signs, nil, &buf); err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(buf.Bytes(), []byte("/Type /Page\n")); n != 2 {
		t.Errorf("five signs made %d pages, want 2", n)
	}
	// A mark that will not decode is dropped rather than failing the run.
	buf.Reset()
	if err := RenderTapSigns(signs[:1], []byte("not a png"), &buf); err != nil {
		t.Errorf("a bad mark should not fail the signs: %v", err)
	}
}
