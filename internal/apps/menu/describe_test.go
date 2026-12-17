package menu

import (
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/prompts"
)

func TestHouseExamplesWrittenFirstAndSkipsTheBeer(t *testing.T) {
	state := &PrintState{
		Config: PrintConfig{Notes: map[string]string{"Mango Orbit": "Old copy.", "Comet Tail": "Written."}},
		Notes:  map[string]string{"wicked nebula": "Scraped.", "comet tail": "Written."},
	}
	got := houseExamples(state, "Mango Orbit")
	if strings.Join(got, "|") != "Written.|Scraped." {
		t.Errorf("examples = %v", got)
	}
}

func TestTypicalWords(t *testing.T) {
	if got := typicalWords(nil); got != 25 {
		t.Errorf("no examples: %d, want 25", got)
	}
	if got := typicalWords([]string{"one two", "one two three four", "a b c d e f"}); got != 4 {
		t.Errorf("median = %d, want 4", got)
	}
}

func TestLastNonEmpty(t *testing.T) {
	got := lastNonEmpty([]string{"a", " ", "b", "c", "d"}, 2)
	if strings.Join(got, ",") != "c,d" {
		t.Errorf("got %v", got)
	}
}

func TestTidyDraft(t *testing.T) {
	if got := tidyDraft(` "Soft and bright — mango up front."` + "\n"); got != "Soft and bright, mango up front." {
		t.Errorf("got %q", got)
	}
}

// A redraft must carry the drafts it is to differ from; a first draft must
// not mention them.
func TestDescribePromptsRender(t *testing.T) {
	sys, err := prompts.Render(promptSet, "system_describe.tmpl", describeSystem{Examples: []string{"Juicy and soft."}, Words: 12})
	if err != nil || !strings.Contains(sys, "- Juicy and soft.") || !strings.Contains(sys, "About 12 words") {
		t.Fatalf("system prompt: %v\n%s", err, sys)
	}
	first, err := prompts.Render(promptSet, "user_describe.tmpl", describeUser{Name: "Mango Orbit", Note: "hazy, mango"})
	if err != nil || strings.Contains(first, "Earlier drafts") || !strings.Contains(first, "Staff note: hazy, mango") {
		t.Fatalf("first draft prompt: %v\n%s", err, first)
	}
	again, err := prompts.Render(promptSet, "user_describe.tmpl", describeUser{Name: "Mango Orbit", Previous: []string{"Soft mango."}})
	if err != nil || !strings.Contains(again, "- Soft mango.") {
		t.Fatalf("redraft prompt: %v\n%s", err, again)
	}
}
