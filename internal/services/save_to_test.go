package services

import (
	"strings"
	"testing"
)

func TestSaveSummary(t *testing.T) {
	tests := []struct {
		name, data, format string
		want               []string
	}{
		{"array", `[{"b":1,"a":"x"},{"c":true}]`, SaveFormatJSON, []string{"Saved to raw/x (", "JSON array, 2 rows", "columns: a, b, c"}},
		{"one row", `[{"a":1}]`, SaveFormatJSON, []string{"1 row;"}},
		{"object", `{"total":1,"items":[1,2]}`, SaveFormatJSON, []string{"JSON object, 2 keys: items, total"}},
		{"scalars", `[1,2,3]`, SaveFormatJSON, []string{"JSON array, 3 rows"}},
		{"bad json", `{nope`, SaveFormatJSON, []string{"not valid JSON"}},
		{"csv", "id,name\n1,a\n2,\"b, c\"\n", SaveFormatCSV, []string{"CSV, 2 rows; header: id, name"}},
		{"csv header only", "id,name\n", SaveFormatCSV, []string{"CSV, 0 rows; header: id, name"}},
		{"unknown format", "hello", "txt", []string{"Saved to raw/x (5 B)"}},
	}
	for _, tc := range tests {
		got := SaveSummary("raw/x", []byte(tc.data), tc.format)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q lacks %q", tc.name, got, w)
			}
		}
		if !strings.Contains(got, "not in this reply") {
			t.Errorf("%s: summary does not say where the data is: %q", tc.name, got)
		}
	}
}
