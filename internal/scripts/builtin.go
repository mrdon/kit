package scripts

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// Built-in scripts ship inside Kit and are the same for every tenant.
// They have no rows: nothing a tenant does can change one, and the
// source that runs is the source compiled in. Everyone in a tenant may
// run them, like a tenant script.

//go:embed builtins/*.py
var builtinFS embed.FS

// Builtin is one embedded script.
type Builtin struct {
	Name   string
	Source string
	Spec   Spec
	SHA256 string
}

type builtinDef struct {
	name, file string
	spec       Spec
}

var builtinDefs = []builtinDef{
	{
		name: "csv-summary", file: "builtins/csv-summary.py",
		spec: Spec{
			Description: "Summarise a CSV kept file: row count, and per column how many cells are filled and the min, max and mean of numeric ones.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"file": {"type": "string", "description": "The kept file to summarise: its file_id (see list_kept_files)."},
					"max_columns": {"type": "integer", "minimum": 1, "maximum": 500, "description": "How many columns to describe (default 50)."}
				},
				"required": ["file"]
			}`),
			OutputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"rows": {"type": "integer"},
					"columns": {"type": "array", "items": {"type": "object", "additionalProperties": true, "properties": {
						"name": {"type": "string"}, "filled": {"type": "integer"}}}}
				},
				"required": ["rows", "columns"]
			}`),
			Inputs:      []Input{{Name: "data.csv", Arg: "file", Source: SourceKeptFile}},
			TimeoutSecs: 60,
			SampleArgs:  json.RawMessage(`{"file":"sample"}`),
			SampleFiles: map[string]string{"data.csv": "item,price\nPilsner,6.5\nStout,7\n"},
		},
	},
}

var (
	builtinOnce sync.Once
	builtins    map[string]*Builtin
)

func loadBuiltins() {
	builtins = map[string]*Builtin{}
	for _, d := range builtinDefs {
		src, err := builtinFS.ReadFile(d.file)
		if err != nil {
			panic(fmt.Sprintf("built-in script %s: %v", d.name, err))
		}
		spec := d.spec
		if spec.InputSchema, err = ParseSchema(spec.InputSchema, "input_schema"); err != nil {
			panic(fmt.Sprintf("built-in script %s: %v", d.name, err))
		}
		if spec.OutputSchema, err = ParseSchema(spec.OutputSchema, "output_schema"); err != nil {
			panic(fmt.Sprintf("built-in script %s: %v", d.name, err))
		}
		// The same text rules as a saved script: a built-in is read by
		// agents and shown to people too.
		if err := errors.Join(CheckText("source", string(src), true), CheckSource(string(src)), CheckSpec(spec)); err != nil {
			panic(fmt.Sprintf("built-in script %s: %v", d.name, err))
		}
		sum, err := ContentHash(string(src), spec)
		if err != nil {
			panic(fmt.Sprintf("built-in script %s: %v", d.name, err))
		}
		builtins[d.name] = &Builtin{Name: d.name, Source: string(src), Spec: spec, SHA256: sum}
	}
}

// GetBuiltin returns the built-in script of that name, or nil.
func GetBuiltin(name string) *Builtin {
	builtinOnce.Do(loadBuiltins)
	return builtins[name]
}

// Builtins lists the built-in scripts, by name.
func Builtins() []*Builtin {
	builtinOnce.Do(loadBuiltins)
	out := make([]*Builtin, 0, len(builtins))
	for _, b := range builtins {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
