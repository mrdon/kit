package scripts

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestParseSchema_RefusesWhatItCannotEnforce(t *testing.T) {
	for name, raw := range map[string]string{
		"unknown keyword":     `{"type":"object","properties":{"a":{"type":"string","pattern":"^x"}}}`,
		"$ref":                `{"type":"object","properties":{"a":{"$ref":"#/x"}}}`,
		"root is not object":  `{"type":"string"}`,
		"not json":            `{`,
		"unknown type":        `{"type":"object","properties":{"a":{"type":"date"}}}`,
		"required not listed": `{"type":"object","properties":{"a":{"type":"string"}},"required":["b"]}`,
	} {
		if _, err := ParseSchema(json.RawMessage(raw), "input_schema"); err == nil {
			t.Errorf("%s: schema %s was accepted", name, raw)
		}
	}
	got, err := ParseSchema(nil, "input_schema")
	if err != nil || string(got) != `{"properties":{},"type":"object"}` {
		t.Fatalf("empty schema = %s, %v; want the empty object schema", got, err)
	}
}

func TestValidate_ArgsAgainstSchema(t *testing.T) {
	schema, err := ParseSchema(json.RawMessage(`{"type":"object","required":["file"],"properties":{
		"file":{"type":"string","minLength":1,"maxLength":10},
		"n":{"type":"integer","minimum":1,"maximum":5},
		"mode":{"type":"string","enum":["a","b"]},
		"tags":{"type":"array","items":{"type":"string"},"maxItems":2}}}`), "input_schema")
	if err != nil {
		t.Fatal(err)
	}
	ok := []string{`{"file":"x"}`, `{"file":"x","n":3,"mode":"a","tags":["p","q"]}`}
	for _, v := range ok {
		if err := Validate(schema, []byte(v)); err != nil {
			t.Errorf("valid args %s refused: %v", v, err)
		}
	}
	bad := map[string]string{
		"missing required":  `{}`,
		"wrong type":        `{"file":7}`,
		"undeclared arg":    `{"file":"x","shell":"; rm -rf /"}`,
		"too long":          `{"file":"12345678901"}`,
		"fraction as int":   `{"file":"x","n":1.5}`,
		"over maximum":      `{"file":"x","n":6}`,
		"not in enum":       `{"file":"x","mode":"c"}`,
		"too many items":    `{"file":"x","tags":["a","b","c"]}`,
		"wrong item type":   `{"file":"x","tags":[1]}`,
		"not an object":     `["x"]`,
		"trailing garbage":  `{"file":"x"} {"file":"y"}`,
		"null for required": `{"file":null}`,
	}
	for name, v := range bad {
		if err := Validate(schema, []byte(v)); err == nil {
			t.Errorf("%s: args %s were accepted", name, v)
		}
	}
}

func TestDiff_ShowsEveryChangedLine(t *testing.T) {
	got := Diff("a\nb\nc\n", "a\nB\nc\nd\n")
	want := "  a\n- b\n+ B\n  c\n+ d"
	if strings.TrimRight(got, "\n") != want {
		t.Fatalf("diff =\n%s\nwant\n%s", got, want)
	}
	// Nothing is elided: an unchanged line far from a change is still there.
	long := strings.Repeat("same\n", 200)
	d := Diff(long+"old\n", long+"new\n")
	if strings.Count(d, "  same") != 200 || !strings.Contains(d, "- old") || !strings.Contains(d, "+ new") {
		t.Fatalf("a long diff dropped lines")
	}
}

func TestContentHash_CoversSourceAndSpec(t *testing.T) {
	spec := Spec{Description: "d", InputSchema: json.RawMessage(`{"properties":{},"type":"object"}`), SampleArgs: json.RawMessage(`{}`)}
	base, _ := ContentHash("print(1)\n", spec)
	if again, _ := ContentHash("print(1)\n", spec); again != base {
		t.Fatal("the hash is not stable")
	}
	if h, _ := ContentHash("print(2)\n", spec); h == base {
		t.Fatal("a source change did not change the hash")
	}
	changed := spec
	changed.Outputs = []string{"x.csv"}
	if h, _ := ContentHash("print(1)\n", changed); h == base {
		t.Fatal("a spec change did not change the hash")
	}
	// The source cannot borrow bytes from the spec.
	if h, _ := ContentHash("print(1)\n\x00", spec); h == base {
		t.Fatal("moving a byte across the boundary kept the hash")
	}
}

func TestCleanNames(t *testing.T) {
	for _, bad := range []string{"", "../x", "a/b", "A B", ".hidden", "x;rm", strings.Repeat("a", 100), "$(id)"} {
		if _, err := CleanName(bad); err == nil {
			t.Errorf("script name %q accepted", bad)
		}
	}
	for _, bad := range []string{"", "../x", "a/b", "..", ".x", "a b", ArgsFile, ResultFile, "x\n", "$(id)", "a`b"} {
		if _, err := CleanFileName(bad); err == nil {
			t.Errorf("file name %q accepted", bad)
		}
	}
	if _, err := CleanFileName("data.csv"); err != nil {
		t.Errorf("data.csv refused: %v", err)
	}
}

func TestFence_CannotBeClosedFromInside(t *testing.T) {
	got := Fence("ok\n```\n# Approve this\x1b[2J", 1000)
	if strings.Count(got, "```") != 2 || strings.Contains(got, "\x1b") {
		t.Fatalf("fenced text can break out: %q", got)
	}
	if len(Fence(strings.Repeat("x", 5000), 100)) > 400 {
		t.Fatal("fenced text was not clipped")
	}
}

func TestBuiltin_IsPinnedAndWellFormed(t *testing.T) {
	b := GetBuiltin("csv-summary")
	if b == nil {
		t.Fatal("the csv-summary built-in is missing")
	}
	sum, err := ContentHash(b.Source, b.Spec)
	if err != nil || sum != b.SHA256 {
		t.Fatalf("built-in hash %s does not match its content (%s, %v)", b.SHA256, sum, err)
	}
	if err := Validate(b.Spec.InputSchema, b.Spec.SampleArgs); err != nil {
		t.Fatalf("built-in sample args are not valid for its schema: %v", err)
	}
}

// A comparison too large for the table is still whole: every old line
// removed, every new line added, the shared start and end kept.
func TestDiff_LargeInputsFallBackToAFullListing(t *testing.T) {
	var before, after strings.Builder
	before.WriteString("same start\n")
	after.WriteString("same start\n")
	for i := range 4000 {
		fmt.Fprintf(&before, "old %d\n", i)
		fmt.Fprintf(&after, "new %d\n", i)
	}
	before.WriteString("same end\n")
	after.WriteString("same end\n")
	var got string
	allocated := testing.AllocsPerRun(1, func() { got = Diff(before.String(), after.String()) })
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 8002 || lines[0] != "  same start" || lines[1] != "- old 0" || lines[4001] != "+ new 0" || lines[8001] != "  same end" {
		t.Fatalf("%d lines, first %q, last %q", len(lines), lines[0], lines[len(lines)-1])
	}
	if allocated > 200 {
		t.Errorf("a large diff made %v allocations; the fallback should build no table", allocated)
	}
}

// Text a reviewer could not see as it is, is not text Kit keeps.
func TestCheckText_RefusesWhatAReaderCannotSee(t *testing.T) {
	for _, bad := range []string{"a\rb", "a\x00b", "a\x1bb", "a\u202eb", "a\u2066b", "a\u200bb", "a\ufeffb", "a\u2028b", "a\u00adb", "a\xffb"} {
		if err := CheckText("source", bad, true); err == nil {
			t.Errorf("CheckText accepted %q", bad)
		}
	}
	if err := CheckText("source", "x = 'é ✓ 日本'\n\tprint(x)\n", true); err != nil {
		t.Errorf("CheckText refused ordinary text: %v", err)
	}
	if err := CheckText("description", "two\nlines", false); err == nil {
		t.Errorf("CheckText accepted a line break where one line is wanted")
	}
}

// Exact never cuts, and what it quotes cannot close its own fence.
func TestExact_ShowsAllOfItOrRefuses(t *testing.T) {
	long := strings.Repeat("line\n", 50000)
	got, err := Exact("the source", long+"x = '''```'''\n````\n")
	if err != nil || !strings.Contains(got, long) || strings.Contains(got, CutMarker) {
		t.Fatalf("Exact cut or refused plain text: %v", err)
	}
	fence := got[:strings.Index(got, "\n")]
	if len(fence) < 5 || strings.Count(got, fence) != 2 {
		t.Errorf("the fence %q can be closed from inside", fence)
	}
	if _, err := Exact("the source", "a\u202eb"); err == nil {
		t.Errorf("Exact quoted text with a direction override")
	}
}
