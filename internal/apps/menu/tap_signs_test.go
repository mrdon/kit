package menu

import (
	"bytes"
	"strings"
	"testing"
)

func TestTapSignCorner(t *testing.T) {
	cases := []struct {
		size  string
		tulip bool
		want  string
	}{
		{"9oz", true, "9oz T"},
		{"16oz", true, "16oz T"},
		{"9 oz", true, "9oz T"},
		// A pint glass needs no note, and nor does a soda Untappd lists at
		// 12oz that pours into a 16oz glass.
		{"16oz", false, ""},
		{"12oz", false, ""},
		{"", true, ""},
	}
	for _, c := range cases {
		if got := tapSignCorner(c.size, c.tulip); got != c.want {
			t.Errorf("tapSignCorner(%q, %v) = %q, want %q", c.size, c.tulip, got, c.want)
		}
	}
}

func TestTulipBySize(t *testing.T) {
	for size, want := range map[string]bool{
		"9oz": true, "12oz": true, "10oz": true, "16oz": false, "20oz": false,
		"12 oz can": false, "": false, "750ml bottle": false,
	} {
		if got := tulipBySize(size); got != want {
			t.Errorf("tulipBySize(%q) = %v, want %v", size, got, want)
		}
	}
}

func TestTapSignTapsMarksOverrideSize(t *testing.T) {
	b := &Board{Taps: []Tap{
		{Name: "Mendacious", Size: "16oz"},     // marked tulip
		{Name: "Newtonian", Size: "16oz"},      // pint
		{Name: "Third  Stage", Size: "9oz"},    // tulip by size
		{Name: "Punch Out Soda", Size: "12oz"}, // marked not
	}}
	got := tapSignTaps(b, map[string]bool{"mendacious": true, "Punch Out Soda": false})
	want := []struct {
		corner string
		marked bool
	}{{"16oz T", true}, {"", false}, {"9oz T", false}, {"", true}}
	for i, w := range want {
		if got[i].Corner != w.corner || got[i].Marked != w.marked {
			t.Errorf("%s = %q marked %v, want %q marked %v",
				got[i].Name, got[i].Corner, got[i].Marked, w.corner, w.marked)
		}
	}
}

func TestSetTulipMarkStoresOnlyExceptions(t *testing.T) {
	marks := setTulipMark(map[string]bool{}, "Mendacious", "16oz", true)
	if !marks["Mendacious"] {
		t.Fatalf("a 16oz tulip should be stored: %v", marks)
	}
	// Back to what the size says: the mark goes, matched loosely by name.
	marks = setTulipMark(marks, "  mendacious ", "16oz", false)
	if len(marks) != 0 {
		t.Errorf("a mark matching the size should be dropped: %v", marks)
	}
	marks = setTulipMark(marks, "Third Stage", "9oz", true)
	if len(marks) != 0 {
		t.Errorf("a 9oz tulip is the default and needs no mark: %v", marks)
	}
	marks = setTulipMark(marks, "Punch Out Soda", "12oz", false)
	if on, ok := marks["Punch Out Soda"]; !ok || on {
		t.Errorf("a 12oz pour in a pint glass should be stored as not: %v", marks)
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
