package task

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/testdb"
)

// A person's notes for their triage are cut on a character, not a byte:
// cut mid-character, the last one reached the model as garbage.
func TestBriefExtra_CutsOnACharacter(t *testing.T) {
	long := strings.Repeat("é", triageExtraMax+50)
	got := briefExtra("  " + long + "  ")
	if !utf8.ValidString(got) {
		t.Fatal("the cut left half a character")
	}
	if n := utf8.RuneCountInString(got); n != triageExtraMax {
		t.Errorf("kept %d characters, want %d", n, triageExtraMax)
	}
	if got := briefExtra("  short note "); got != "short note" {
		t.Errorf("a short note came back as %q", got)
	}
}

// When Kit cannot tell whether triage is on, the built-in intake stands
// down for this sweep: reading a mailbox twice is the outcome to avoid.
func TestLegacyIntakeYields_WhenItCannotTell(t *testing.T) {
	pool := testdb.Open(t)
	a := &TaskApp{svc: &TaskService{pool: pool}}
	tenant := uuid.New() // no such workspace: nothing is on for it

	if a.legacyIntakeYields(context.Background(), tenant) {
		t.Fatal("with no triage schedule the built-in intake should run")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the query fails
	if _, err := a.triageOn(ctx, tenant); err == nil {
		t.Fatal("setup: the check should have failed on a cancelled context")
	}
	if !a.legacyIntakeYields(ctx, tenant) {
		t.Error("an error reading whether triage is on should count as on")
	}
}
