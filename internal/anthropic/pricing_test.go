package anthropic

import (
	"math"
	"testing"
)

func TestEstimateCost(t *testing.T) {
	u := Usage{InputTokens: 10_000, OutputTokens: 1_000, CacheReadInputTokens: 20_000, CacheCreationInputTokens: 4_000}
	got, ok := EstimateCost("claude-sonnet-5-5", u)
	if !ok {
		t.Fatal("sonnet not priced")
	}
	// 10k*3 + 4k*3*1.25 + 20k*3*0.1 + 1k*15, per million.
	want := (10_000*3 + 4_000*3*1.25 + 20_000*3*0.1 + 1_000*15) / 1e6
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("cost = %v, want %v", got, want)
	}
	if _, ok := EstimateCost("something-else", u); ok {
		t.Fatal("unknown model priced")
	}
}

func TestEstimateCostOrMax(t *testing.T) {
	u := Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000}

	known, ok := EstimateCostOrMax("claude-sonnet-4-5", u)
	want, _ := EstimateCost("claude-sonnet-4-5", u)
	if !ok || known != want {
		t.Errorf("a known model: $%v known=%v, want EstimateCost's $%v", known, ok, want)
	}

	// An unrecognised model is never free: it is charged at the dearest
	// family in the table, whichever that is.
	dearest := 0.0
	for family := range prices {
		if c, _ := EstimateCost(family, u); c > dearest {
			dearest = c
		}
	}
	got, ok := EstimateCostOrMax("claude-mystery-9", u)
	if ok || got != dearest || got <= 0 {
		t.Errorf("an unknown model: $%v known=%v, want $%v and not known", got, ok, dearest)
	}
	if free, _ := EstimateCost("claude-mystery-9", u); free != 0 {
		t.Errorf("EstimateCost itself still reports an unknown model as unpriced, got $%v", free)
	}
}
