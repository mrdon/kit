package scripts

import (
	"encoding/json"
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
