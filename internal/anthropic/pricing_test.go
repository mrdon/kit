package anthropic

import (
	"math"
	"testing"
)

// One million of each kind of token, so a cost reads as the sum of the
// four list prices.
var millionEach = Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadInputTokens: 1_000_000, CacheCreationInputTokens: 1_000_000}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// The list prices on platform.claude.com/docs/en/about-claude/pricing as
// of 2026-12-19, per million tokens: input, 5-minute cache write, cache
// hit, output.
func TestEstimateCost_ListPricesByModel(t *testing.T) {
	cases := []struct {
		model                string
		in, write, read, out float64
	}{
		{"claude-fable-5-2", 8, 10, 0.20, 40},
		{"claude-mythos-5-2", 8, 10, 0.20, 40},
		{"claude-fable-5-1", 10, 12.50, 0.25, 50},
		{"claude-mythos-5-1", 10, 12.50, 0.25, 50},
		{"claude-fable-5", 10, 12.50, 1, 50},
		{"claude-mythos-5", 10, 12.50, 1, 50},
		{"claude-fable-6", 10, 12.50, 1, 50},
		{"claude-opus-5-5", 4, 5, 0.20, 20},
		{"claude-opus-5", 5, 6.25, 0.50, 25},
		{"claude-opus-4-8", 5, 6.25, 0.50, 25},
		{"claude-sonnet-5-5", 2, 2.50, 0.10, 10},
		{"claude-sonnet-5", 2, 2.50, 0.20, 10},
		{"claude-sonnet-4-6", 3, 3.75, 0.30, 15},
		{"claude-haiku-4-5", 1, 1.25, 0.10, 5},
		{"claude-haiku-4-5-20251001", 1, 1.25, 0.10, 5},
		// A dated snapshot is priced as its model.
		{"claude-sonnet-5-5-20260915", 2, 2.50, 0.10, 10},
		// A generation the table has not caught up with: its family's
		// dearest rate, never a cheaper one.
		{"claude-haiku-6", 1, 1.25, 0.10, 5},
		{"claude-sonnet-6-1", 3, 3.75, 0.30, 15},
		{"claude-opus-5-7", 5, 6.25, 0.50, 25},
	}
	for _, tc := range cases {
		got, ok := EstimateCost(tc.model, millionEach)
		if want := tc.in + tc.write + tc.read + tc.out; !ok || !near(got, want) {
			t.Errorf("%s: $%v known=%v, want $%v", tc.model, got, ok, want)
		}
	}
	if _, ok := EstimateCost("something-else", millionEach); ok {
		t.Error("a model of no known family was priced")
	}
}

// Haiku 5.5 is a tenth of Haiku 4.5's price up to a 100,000-token prompt
// and half of it beyond, counted per request over input, cache reads and
// cache writes together.
func TestEstimateCost_Haiku55IsPricedByPromptLength(t *testing.T) {
	short := Usage{InputTokens: 10_000, OutputTokens: 1_000, CacheReadInputTokens: 20_000, CacheCreationInputTokens: 4_000}
	got, _ := EstimateCost("claude-haiku-5-5", short)
	if want := (10_000*0.10 + 4_000*0.125 + 20_000*0.01 + 1_000*0.50) / 1e6; !near(got, want) {
		t.Errorf("a 34k-token prompt cost $%v, want $%v", got, want)
	}
	atLimit := Usage{InputTokens: 10_000, CacheReadInputTokens: 90_000, OutputTokens: 1_000}
	got, _ = EstimateCost("claude-haiku-5-5", atLimit)
	if want := (10_000*0.10 + 90_000*0.01 + 1_000*0.50) / 1e6; !near(got, want) {
		t.Errorf("a prompt of exactly 100k tokens cost $%v, want the lower price $%v", got, want)
	}
	long := Usage{InputTokens: 10_001, CacheReadInputTokens: 90_000, CacheCreationInputTokens: 4_000, OutputTokens: 1_000}
	got, _ = EstimateCost("claude-haiku-5-5", long)
	if want := (10_001*0.50 + 4_000*0.625 + 90_000*0.05 + 1_000*2.50) / 1e6; !near(got, want) {
		t.Errorf("a prompt over 100k tokens cost $%v, want the higher price $%v", got, want)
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
	// rate in the table, whichever that is.
	dearest := 0.0
	for _, rates := range []map[string]rate{modelRates, familyRates} {
		for _, r := range rates {
			dearest = max(dearest, r.cost(u))
		}
	}
	got, ok := EstimateCostOrMax("claude-mystery-9", u)
	if ok || got != dearest {
		t.Errorf("an unknown model: $%v known=%v, want $%v and not known", got, ok, dearest)
	}
	// Today that is Fable 5 and Mythos 5 at $10 in, $50 out. No listed
	// model may cost more than the fallback, with or without caching.
	if !near(got, 60) {
		t.Errorf("an unknown model: $%v, want the Fable 5 list price $60", got)
	}
	for _, id := range []string{"claude-fable-5", "claude-fable-5-1", "claude-fable-5-2", "claude-mythos-5", "claude-opus-5", "claude-opus-5-5"} {
		listed, _ := EstimateCost(id, millionEach)
		if fallback, _ := EstimateCostOrMax("claude-mystery-9", millionEach); listed > fallback {
			t.Errorf("%s costs $%v, more than the unknown-model fallback $%v", id, listed, fallback)
		}
	}
	if free, _ := EstimateCost("claude-mystery-9", u); free != 0 {
		t.Errorf("EstimateCost itself still reports an unknown model as unpriced, got $%v", free)
	}
}

// The compiled-in defaults are what Kit runs on until the Models API
// answers: each must have a price of its own, not a family fallback.
func TestDefaultModelsAreInThePriceTable(t *testing.T) {
	for _, id := range []string{DefaultOpus, DefaultSonnet, DefaultHaiku} {
		if _, ok := modelRates[id]; !ok {
			t.Errorf("%s has no entry in modelRates: add its list price when the default moves", id)
		}
	}
}
