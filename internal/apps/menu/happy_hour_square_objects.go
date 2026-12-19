package menu

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/apps/square"
)

// The standing happy hour objects in Square, and how a push rewrites them.
//
// Kit keeps one set of objects per price group -- a discount, a product set
// naming the beers' pours, a pricing rule tying them together -- plus one
// time period per happy hour day, which every rule points at. A push updates
// these in place, with their real ids and current versions, and creates only
// what is missing. It never deletes: a rule that is no longer needed is given
// an end date in the past instead, and is reused when a group is needed
// again, so the set never grows past the most groups there have ever been.

// hhStanding is what Square holds now of the objects Kit recorded.
type hhStanding struct {
	rules   []map[string]any          // PRICING_RULE objects, sorted by id
	periods []map[string]any          // TIME_PERIOD objects, sorted by id
	byID    map[string]map[string]any // every object found, by id
}

// loadStanding reads back the recorded objects. One Square no longer has
// (deleted by hand in the dashboard) is simply not found, and a fresh one is
// made in its place.
func loadStanding(ctx context.Context, client *square.Client, ids []string) (hhStanding, error) {
	st := hhStanding{byID: map[string]map[string]any{}}
	if len(ids) == 0 {
		return st, nil
	}
	objs, err := client.ListCatalogObjects(ctx, "PRICING_RULE,DISCOUNT,PRODUCT_SET,TIME_PERIOD")
	if err != nil {
		return st, fmt.Errorf("reading the happy hour objects: %w", err)
	}
	for _, o := range objs {
		id, _ := o["id"].(string)
		if !slices.Contains(ids, id) {
			continue
		}
		st.byID[id] = o
		switch o["type"] {
		case "PRICING_RULE":
			st.rules = append(st.rules, o)
		case "TIME_PERIOD":
			st.periods = append(st.periods, o)
		}
	}
	byObjectID := func(list []map[string]any) {
		sort.Slice(list, func(i, j int) bool { return objID(list[i]) < objID(list[j]) })
	}
	byObjectID(st.rules)
	byObjectID(st.periods)
	return st, nil
}

// ids is every object found, for recording alongside what a push creates.
func (st hhStanding) ids() []string {
	out := make([]string, 0, len(st.byID))
	for id := range st.byID {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// slot is an existing object's id and version, or a "#temp" id when Square
// has none to reuse.
func (st hhStanding) slot(id, temp string) (string, int64) {
	if o, ok := st.byID[id]; ok {
		return id, objVersion(o)
	}
	return temp, 0
}

// standingObjects is the batch that brings Square to groups on h's schedule.
// With no groups (happy hour switched off, or nothing to discount) it only
// expires the rules Square has. today is the tenant's local date.
func standingObjects(h HappyHour, groups []hhGroup, st hhStanding, today time.Time) []map[string]any {
	var objs []map[string]any
	var periodIDs []string
	if len(groups) > 0 {
		objs, periodIDs = periodObjects(h, st, today)
	}
	for i, g := range groups {
		var rule map[string]any
		if i < len(st.rules) {
			rule = st.rules[i]
		}
		objs = append(objs, groupObjects(i, g, rule, periodIDs, st)...)
	}
	for i := len(groups); i < len(st.rules); i++ {
		if exp := expireRule(st.rules[i], today); exp != nil {
			objs = append(objs, exp)
		}
	}
	return objs
}

// periodObjects writes one time period per happy hour day, reusing the ones
// Square has. Spare periods (fewer days than before) are left alone: no rule
// points at them any more.
func periodObjects(h HappyHour, st hhStanding, today time.Time) ([]map[string]any, []string) {
	var objs []map[string]any
	ids := make([]string, 0, len(h.Days))
	for i, day := range h.Days {
		id, version := fmt.Sprintf("#hh-period-%d", i), int64(0)
		if i < len(st.periods) {
			id, version = st.slot(objID(st.periods[i]), id)
		}
		objs = append(objs, withVersion(map[string]any{
			"type": "TIME_PERIOD", "id": id,
			"time_period_data": map[string]any{"event": hhEvent(h, day, today)},
		}, version))
		ids = append(ids, id)
	}
	return objs, ids
}

// groupObjects is one price group's discount, product set and rule. rule is
// the existing rule this group takes over, nil for a new one; its discount
// and product set are reused along with it.
func groupObjects(i int, g hhGroup, rule map[string]any, periodIDs []string, st hhStanding) []map[string]any {
	discID, discVer := fmt.Sprintf("#hh-discount-%d", i), int64(0)
	setID, setVer := fmt.Sprintf("#hh-set-%d", i), int64(0)
	ruleID, ruleVer := fmt.Sprintf("#hh-rule-%d", i), int64(0)
	if rule != nil {
		data, _ := rule["pricing_rule_data"].(map[string]any)
		d, _ := data["discount_id"].(string)
		p, _ := data["match_products_id"].(string)
		discID, discVer = st.slot(d, discID)
		setID, setVer = st.slot(p, setID)
		ruleID, ruleVer = objID(rule), objVersion(rule)
	}
	ids := make([]string, len(g.Beers))
	names := make([]string, len(g.Beers))
	for j, b := range g.Beers {
		ids[j], names[j] = b.VariationID, b.ItemName
	}
	currency := g.Beers[0].Currency
	if currency == "" {
		currency = "USD"
	}
	return []map[string]any{
		withVersion(map[string]any{"type": "DISCOUNT", "id": discID, "discount_data": map[string]any{
			"name":             "Happy Hour",
			"discount_type":    "FIXED_AMOUNT",
			"amount_money":     map[string]any{"amount": g.OffCents, "currency": currency},
			"modify_tax_basis": "MODIFY_TAX_BASIS",
		}}, discVer),
		withVersion(map[string]any{"type": "PRODUCT_SET", "id": setID, "product_set_data": map[string]any{
			"name":            "Happy Hour: " + strings.Join(names, ", "),
			"product_ids_any": ids,
		}}, setVer),
		withVersion(map[string]any{"type": "PRICING_RULE", "id": ruleID, "pricing_rule_data": map[string]any{
			"name":              "Happy Hour",
			"discount_id":       discID,
			"match_products_id": setID,
			"time_period_ids":   periodIDs,
		}}, ruleVer),
	}
}

// expireRule gives a rule that is no longer needed an end date of yesterday,
// so it stops applying without being deleted. nil when it already has one.
// The upsert replaces the whole object, so it is the rule as Square sent it
// with only the end date changed.
func expireRule(rule map[string]any, today time.Time) map[string]any {
	data, _ := rule["pricing_rule_data"].(map[string]any)
	yesterday := today.AddDate(0, 0, -1).Format(time.DateOnly)
	if until, _ := data["valid_until_date"].(string); until != "" && until <= yesterday {
		return nil
	}
	next := make(map[string]any, len(data)+1)
	maps.Copy(next, data)
	next["valid_until_date"] = yesterday
	delete(next, "valid_until_local_time")
	return withVersion(map[string]any{
		"type": "PRICING_RULE", "id": objID(rule), "pricing_rule_data": next,
	}, objVersion(rule))
}

// hhEvent is the iCalendar event Square's time period takes: the window,
// weekly on one day, from the first such day on or after the start date.
//
//	BEGIN:VEVENT
//	DTSTART:20261012T150000
//	DURATION:PT2H
//	RRULE:FREQ=WEEKLY;BYDAY=MO
//	END:VEVENT
func hhEvent(h HappyHour, day string, today time.Time) string {
	from := today
	if h.StartsOn != "" {
		if d, err := time.ParseInLocation(time.DateOnly, h.StartsOn, today.Location()); err == nil {
			from = d
		}
	}
	want := slices.Index(dayCodes, day)
	for (int(from.Weekday())+6)%7 != want {
		from = from.AddDate(0, 0, 1)
	}
	start, _ := parseClock(h.Start)
	end, _ := parseClock(h.End)
	return fmt.Sprintf("BEGIN:VEVENT\nDTSTART:%sT%02d%02d00\nDURATION:%s\nRRULE:FREQ=WEEKLY;BYDAY=%s\nEND:VEVENT",
		from.Format("20060102"), start/60, start%60, isoDuration(end-start), strings.ToUpper(day[:2]))
}

// isoDuration writes minutes as an iCalendar duration: PT2H, PT1H30M, PT45M.
func isoDuration(minutes int) string {
	s := "PT"
	if h := minutes / 60; h > 0 {
		s += fmt.Sprintf("%dH", h)
	}
	if m := minutes % 60; m > 0 {
		s += fmt.Sprintf("%dM", m)
	}
	return s
}

// withVersion adds the version an update of an existing object must carry.
// A new object (version 0) carries none.
func withVersion(o map[string]any, version int64) map[string]any {
	if version != 0 {
		o["version"] = version
	}
	return o
}

func objID(o map[string]any) string {
	id, _ := o["id"].(string)
	return id
}

// objVersion reads the version a catalog list decoded as a JSON number.
func objVersion(o map[string]any) int64 {
	switch v := o["version"].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	}
	return 0
}
