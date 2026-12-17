package menu

import (
	"strings"
	"testing"
)

// A tap drink off the menu is archived whole; what was never a tap drink,
// a near name awaiting a rename, and an already archived item are left.
func TestPlanSquareArchivesOffMenuDrink(t *testing.T) {
	rows := []Beer{soda("Graviton Grapefruit Soda"), soda("Regulus Root Beer"), soda("Cherry Nova Soda"), beer("Newtonian", "6.50", "3")}
	gaia := rawItem("GAIA", "Gaia Green Soda", rawVar("GAIA-R", "Regular", 450), rawVar("GAIA-4", "4oz", 300))
	gaia.Archived = true
	cat := sqCatalog{Items: []sqItem{
		rawItem("GRAV", "Graviton Grapefruit Soda", rawVar("GRAV-R", "Regular", 450), rawVar("GRAV-4", "4oz", 300)),
		rawItem("REG", "Regulus Root Beer", rawVar("REG-R", "Regular", 450), rawVar("REG-4", "4oz", 300)),
		rawItem("CN", "Cherry Nova Sodas", rawVar("CN-R", "Regular", 450), rawVar("CN-4", "4oz", 300)),
		rawItem("NEW", "Newtonian", rawVar("N16", "16oz", 650), rawVar("N4", "4oz", 300)),
		rawItem("PO", "Punch Out Soda", rawVar("PO-R", "Regular", 450), rawVar("PO-4", "4oz", 300)),
		rawItem("SODA", "Soda", rawVar("SODA-R", "Regular", 300)),
		rawItem("MISC", "Misc Beer", rawVar("MISC-16", "16oz", 650), rawVar("MISC-4", "4oz", 300)),
		gaia,
	}}
	plan := planSquare(rows, cat, map[string]bool{})
	var archived []string
	for _, c := range plan.Counts {
		if c.Item != nil {
			archived = append(archived, c.ObjectID)
			if obj(c.Item, "item_data")["is_archived"] != true || len(objs(obj(c.Item, "item_data"), "variations")) != 2 {
				t.Fatalf("want %s archived with both sizes, got %+v", c.ObjectID, c.Item)
			}
		}
	}
	if strings.Join(archived, ",") != "PO" {
		t.Fatalf("want only Punch Out archived, got %v\n%s", archived, summaries(plan))
	}
}

// A tap list that loads short archives nothing.
func TestPlanSquareArchiveGuardsShortTapList(t *testing.T) {
	rows := []Beer{beer("Newtonian", "6.50", "3"), beer("Little Dipper", "6.50", "3")}
	items := []sqItem{
		rawItem("NEW", "Newtonian", rawVar("N16", "16oz", 650), rawVar("N4", "4oz", 300)),
		rawItem("LD", "Little Dipper", rawVar("L16", "16oz", 650), rawVar("L4", "4oz", 300)),
	}
	for _, n := range []string{"Wicked Nebula", "Mars Water", "Black Array"} {
		items = append(items, rawItem(n, n, rawVar(n+"16", "16oz", 650), rawVar(n+"4", "4oz", 300)))
	}
	plan := planSquare(rows, sqCatalog{Items: items}, map[string]bool{})
	for _, c := range plan.Counts {
		if c.Item != nil {
			t.Fatalf("archived %s from a short tap list", c.ObjectID)
		}
	}
	if !strings.Contains(strings.Join(plan.Notes, "\n"), "none were archived") {
		t.Fatalf("want a note, got %v", plan.Notes)
	}
}
