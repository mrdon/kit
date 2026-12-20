package anthropic

import (
	"regexp"
	"strings"
)

// List prices, used to put a dollar figure next to a chat turn and to
// charge agent runs against their daily budget. Source, checked
// 2026-12-19: https://platform.claude.com/docs/en/about-claude/pricing
// ("Model pricing" and "Long context pricing"). Keep these in step with
// that page: a budget is only as right as the rate it is counted at.
//
// Prices differ by generation within a family (Haiku 5.5 lists at a tenth
// of Haiku 4.5), so the table is keyed by model id. A model of a known
// family that is not listed is priced at that family's dearest listed
// rate: over-counting trips a budget early, under-counting never trips
// it. A model of no known family is not priced at all by EstimateCost,
// and at the dearest rate in the table by EstimateCostOrMax.
type rate struct {
	// input and output are dollars per million tokens.
	input, output float64
	// cacheRead is the cache-hit price as a multiple of input. Cache
	// writes are 1.25x input on every model (the 5-minute cache, the only
	// one Kit uses).
	cacheRead float64
	// longOver, when set, is the prompt size in tokens (input, cache reads
	// and cache writes together, per request) past which long applies to
	// the whole request.
	longOver int
	long     *rate
}

const cacheWriteMultiple = 1.25

// modelRates is keyed by model id; a dated snapshot of an id
// (claude-haiku-5-5-20261001) is priced as the id.
var modelRates = map[string]rate{
	"claude-fable-5-2":  {input: 8, output: 40, cacheRead: 0.025},
	"claude-mythos-5-2": {input: 8, output: 40, cacheRead: 0.025},
	"claude-fable-5-1":  {input: 10, output: 50, cacheRead: 0.025},
	"claude-mythos-5-1": {input: 10, output: 50, cacheRead: 0.025},
	"claude-opus-5-5":   {input: 4, output: 20, cacheRead: 0.05},
	"claude-sonnet-5-5": {input: 2, output: 10, cacheRead: 0.05},
	"claude-sonnet-5":   {input: 2, output: 10, cacheRead: 0.1},
	"claude-haiku-5-5": {
		input: 0.10, output: 0.50, cacheRead: 0.1,
		longOver: 100_000, long: &rate{input: 0.50, output: 2.50, cacheRead: 0.1},
	},
}

// familyRates prices every other model of a family: the 4.x generations,
// Opus 5, Fable 5 and Mythos 5 at their list price, and a generation this
// table has not caught up with at the same, dearest, rate. (The retired
// Opus 4 and 4.1 listed higher; Kit cannot call them.) Fable and Mythos
// are the dearest rows here, so they are also what a model of no known
// family is charged at by EstimateCostOrMax.
var familyRates = map[string]rate{
	"fable":  {input: 10, output: 50, cacheRead: 0.1},
	"mythos": {input: 10, output: 50, cacheRead: 0.1},
	"haiku":  {input: 1, output: 5, cacheRead: 0.1},
	"sonnet": {input: 3, output: 15, cacheRead: 0.1},
	"opus":   {input: 5, output: 25, cacheRead: 0.1},
}

var snapshotSuffix = regexp.MustCompile(`-\d{8}$`)

// rateFor finds a model's rate. ok is false when not even its family is
// known.
func rateFor(model string) (rate, bool) {
	if r, ok := modelRates[snapshotSuffix.ReplaceAllString(model, "")]; ok {
		return r, true
	}
	for _, family := range []string{"haiku", "sonnet", "opus", "fable", "mythos"} {
		if strings.Contains(model, family) {
			return familyRates[family], true
		}
	}
	return rate{}, false
}

// cost prices one request's usage at r.
func (r rate) cost(u Usage) float64 {
	if r.long != nil && u.InputTokens+u.CacheReadInputTokens+u.CacheCreationInputTokens > r.longOver {
		r = *r.long
	}
	const perTok = 1e-6
	return float64(u.InputTokens)*r.input*perTok +
		float64(u.CacheCreationInputTokens)*r.input*cacheWriteMultiple*perTok +
		float64(u.CacheReadInputTokens)*r.input*r.cacheRead*perTok +
		float64(u.OutputTokens)*r.output*perTok
}

// EstimateCost prices the usage of one request to a model. Price each
// request on its own and add the results up: a model priced by prompt
// length is priced wrongly from a sum of several requests. ok is false
// when the model's family is not in the table.
func EstimateCost(model string, u Usage) (usd float64, ok bool) {
	r, ok := rateFor(model)
	if !ok {
		return 0, false
	}
	return r.cost(u), true
}

// EstimateCostOrMax prices a usage record like EstimateCost, but a model
// whose family is not in the table is priced at the dearest rate that
// is, and known comes back false. For spend limits, which must not read
// an unrecognised model as free.
func EstimateCostOrMax(model string, u Usage) (usd float64, known bool) {
	if usd, ok := EstimateCost(model, u); ok {
		return usd, true
	}
	for _, rates := range []map[string]rate{modelRates, familyRates} {
		for _, r := range rates {
			usd = max(usd, r.cost(u))
			if r.long != nil {
				usd = max(usd, r.long.cost(u))
			}
		}
	}
	return usd, false
}

// RelativePrice is what a typical request costs on a model, in dollars:
// a figure for ranking models by price, not for billing. A model of no
// known family ranks as the dearest there is, so a model Kit has no price
// for is never taken for a cheap one.
func RelativePrice(model string) float64 {
	usd, _ := EstimateCostOrMax(model, Usage{InputTokens: 50_000, OutputTokens: 5_000})
	return usd
}

// Add accumulates another usage record.
func (u *Usage) Add(x Usage) {
	u.InputTokens += x.InputTokens
	u.OutputTokens += x.OutputTokens
	u.CacheCreationInputTokens += x.CacheCreationInputTokens
	u.CacheReadInputTokens += x.CacheReadInputTokens
}
