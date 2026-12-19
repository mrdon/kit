package menu

import (
	"strings"
	"testing"
)

func twoGroups() []hhGroup {
	return []hhGroup{
		{OffCents: 150, Beers: []hhBeer{{ItemName: "Mars Water", VariationID: "V_MW", Currency: "USD"}}},
		{OffCents: 300, Beers: []hhBeer{{ItemName: "Wicked Nebula", VariationID: "V_WN", Currency: "USD"}}},
	}
}

func objectsOfType(objs []map[string]any, typ string) []map[string]any {
	var out []map[string]any
	for _, o := range objs {
		if o["type"] == typ {
			out = append(out, o)
		}
	}
	return out
}

func TestStandingObjectsCreateAScheduledSet(t *testing.T) {
	h := weekdayHH()
	h.StartsOn = "2026-10-12"
	objs := standingObjects(h, twoGroups(), hhStanding{byID: map[string]map[string]any{}}, at("2026-12-18 12:00"))
	periods := objectsOfType(objs, "TIME_PERIOD")
	if len(periods) != 5 || len(objectsOfType(objs, "PRICING_RULE")) != 2 {
		t.Fatalf("got %d periods and %d rules, want one period per weekday and one rule per group",
			len(periods), len(objectsOfType(objs, "PRICING_RULE")))
	}
	event := periods[0]["time_period_data"].(map[string]any)["event"].(string)
	want := "BEGIN:VEVENT\nDTSTART:20261012T150000\nDURATION:PT2H\nRRULE:FREQ=WEEKLY;BYDAY=MO\nEND:VEVENT"
	if event != want {
		t.Errorf("Monday's event =\n%s\nwant\n%s", event, want)
	}
	rule := objectsOfType(objs, "PRICING_RULE")[0]["pricing_rule_data"].(map[string]any)
	if ids := rule["time_period_ids"].([]string); len(ids) != 5 || ids[0] != "#hh-period-0" {
		t.Errorf("rule should point at every day's period, got %v", ids)
	}
	if rule["discount_id"] != "#hh-discount-0" || rule["match_products_id"] != "#hh-set-0" {
		t.Errorf("rule does not tie its own discount and set: %v", rule)
	}
	for _, o := range objs {
		if _, ok := o["version"]; ok {
			t.Errorf("a new object must not carry a version: %v", o)
		}
	}
}

// existingSet is what Square sends back for a push that made two groups and
// a period per weekday.
func existingSet() hhStanding {
	st := hhStanding{byID: map[string]map[string]any{}}
	add := func(o map[string]any) map[string]any {
		st.byID[o["id"].(string)] = o
		return o
	}
	for i, id := range []string{"R1", "R2"} {
		n := string(rune('1' + i))
		st.rules = append(st.rules, add(map[string]any{
			"type": "PRICING_RULE", "id": id, "version": float64(100 + i),
			"pricing_rule_data": map[string]any{"discount_id": "D" + n, "match_products_id": "S" + n},
		}))
		add(map[string]any{"type": "DISCOUNT", "id": "D" + n, "version": float64(200 + i)})
		add(map[string]any{"type": "PRODUCT_SET", "id": "S" + n, "version": float64(300 + i)})
	}
	for _, id := range []string{"T1", "T2", "T3", "T4", "T5"} {
		st.periods = append(st.periods, add(map[string]any{"type": "TIME_PERIOD", "id": id, "version": float64(400)}))
	}
	return st
}

func TestStandingObjectsUpdateInPlace(t *testing.T) {
	objs := standingObjects(weekdayHH(), twoGroups(), existingSet(), at("2026-12-18 12:00"))
	for _, o := range objs {
		id := o["id"].(string)
		if strings.HasPrefix(id, "#") {
			t.Errorf("everything exists already, but %s would be created", id)
		}
		if o["version"] == nil {
			t.Errorf("an update of %s must carry its version", id)
		}
	}
	rule := objectsOfType(objs, "PRICING_RULE")[1]
	if rule["id"] != "R2" || rule["version"] != int64(101) {
		t.Errorf("second group should take over R2 at its version, got %v", rule)
	}
	if d := rule["pricing_rule_data"].(map[string]any)["discount_id"]; d != "D2" {
		t.Errorf("R2 should keep its own discount, got %v", d)
	}
}

func TestStandingObjectsExpireWhatIsNotNeeded(t *testing.T) {
	today := at("2026-12-18 12:00")
	// One group now: R2 is spare.
	objs := standingObjects(weekdayHH(), twoGroups()[:1], existingSet(), today)
	rules := objectsOfType(objs, "PRICING_RULE")
	if len(rules) != 2 {
		t.Fatalf("rules = %d, want R1 rewritten and R2 expired", len(rules))
	}
	spare := rules[1]["pricing_rule_data"].(map[string]any)
	if rules[1]["id"] != "R2" || spare["valid_until_date"] != "2026-12-17" || spare["discount_id"] != "D2" {
		t.Errorf("R2 should keep everything and end yesterday, got %v", rules[1])
	}
	for _, o := range objs {
		if o["id"] == "D2" || o["id"] == "S2" {
			t.Errorf("the spare rule's discount and set are left as they are, not rewritten: %v", o)
		}
	}

	// Switched off: every rule expires and nothing else is written.
	off := standingObjects(weekdayHH(), nil, existingSet(), today)
	if len(off) != 2 || len(objectsOfType(off, "PRICING_RULE")) != 2 {
		t.Errorf("switched off should write only the two expiries, got %d objects", len(off))
	}

	// An expired rule is not rewritten every push.
	st := existingSet()
	for _, r := range st.rules {
		r["pricing_rule_data"].(map[string]any)["valid_until_date"] = "2026-12-01"
	}
	if again := standingObjects(weekdayHH(), nil, st, today); len(again) != 0 {
		t.Errorf("already expired, got %d objects", len(again))
	}
}

func TestEventStartsOnTheFirstMatchingDay(t *testing.T) {
	h := weekdayHH()
	h.Start, h.End = "15:30", "17:15"
	// No start date: from today, a Friday, so Monday's period starts the 21st.
	got := hhEvent(h, "mon", at("2026-12-18 12:00"))
	if !strings.Contains(got, "DTSTART:20261221T153000\nDURATION:PT1H45M\n") {
		t.Errorf("event = %s", got)
	}
	if got := hhEvent(h, "fri", at("2026-12-18 12:00")); !strings.Contains(got, "DTSTART:20261218T153000") ||
		!strings.Contains(got, "BYDAY=FR") {
		t.Errorf("today's day should start today: %s", got)
	}
}
