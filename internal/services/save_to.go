package services

// save_to: an optional argument on read tools that sends the full result
// into the run's sandbox workspace instead of the model's context
// (docs/agent-tasks-and-subagents.md, section 5). The pieces here are
// shared by both tool surfaces: the schema field, the MCP refusal and the
// short summary the tool returns in place of the data.

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// SaveToArg is the name of the argument.
const SaveToArg = "save_to"

// SaveToDescription is the schema text for the argument, identical on the
// agent and MCP surfaces.
const SaveToDescription = "Optional. A workspace path such as raw/square-2027-01.json. The full, untruncated result is " +
	"written there in your sandbox and this tool returns only a short summary (size, rows, columns), so the data " +
	"never enters your context; process it with bash. Only works inside an agent run with a sandbox. " +
	"Not under keep/ (copy there with bash if you want to keep it)."

// SaveToField is the schema field for a read tool's properties.
func SaveToField() map[string]any { return Field("string", SaveToDescription) }

// ErrSaveToMCP is what an MCP read tool answers when save_to is given: a
// harness on MCP has no Kit sandbox to write into.
var ErrSaveToMCP = errors.New("save_to only works inside a Kit agent's sandbox run; " +
	"over MCP there is no workspace to save into, so call the tool without save_to")

// Formats SaveSummary understands.
const (
	SaveFormatJSON = "json"
	SaveFormatCSV  = "csv"
)

const saveSummaryMaxColumns = 40

// SaveSummary describes data saved to path: its size and, for JSON and
// CSV, its shape. It never includes the data itself.
func SaveSummary(path string, data []byte, format string) string {
	head := fmt.Sprintf("Saved to %s (%s", path, FormatBytes(int64(len(data))))
	var shape string
	switch format {
	case SaveFormatJSON:
		shape = jsonShape(data)
	case SaveFormatCSV:
		shape = csvShape(data)
	}
	if shape != "" {
		head += ", " + shape
	}
	return head + "). The data is in your sandbox, not in this reply: read or process it with bash."
}

func jsonShape(data []byte) string {
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "not valid JSON"
	}
	switch t := v.(type) {
	case []any:
		cols := map[string]bool{}
		objects := 0
		for _, row := range t {
			if o, ok := row.(map[string]any); ok {
				objects++
				for k := range o {
					cols[k] = true
				}
			}
		}
		s := fmt.Sprintf("JSON array, %d row%s", len(t), pluralS(len(t)))
		if objects > 0 {
			s += "; columns: " + joinKeys(cols)
		}
		return s
	case map[string]any:
		keys := map[string]bool{}
		for k := range t {
			keys[k] = true
		}
		return fmt.Sprintf("JSON object, %d key%s: %s", len(t), pluralS(len(t)), joinKeys(keys))
	}
	return "JSON value"
}

func csvShape(data []byte) string {
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	header, err := r.Read()
	if err != nil {
		return "empty CSV"
	}
	rows := 0
	for {
		if _, err := r.Read(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return "CSV that could not be fully parsed"
		}
		rows++
	}
	return fmt.Sprintf("CSV, %d row%s; header: %s", rows, pluralS(rows), capList(header))
}

func joinKeys(set map[string]bool) string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return capList(keys)
}

func capList(items []string) string {
	if len(items) > saveSummaryMaxColumns {
		return strings.Join(items[:saveSummaryMaxColumns], ", ") + fmt.Sprintf(", ...and %d more", len(items)-saveSummaryMaxColumns)
	}
	return strings.Join(items, ", ")
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
