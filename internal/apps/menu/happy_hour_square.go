package menu

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/square"
	"github.com/mrdon/kit/internal/models"
)

// Happy hour, as Square rings it.
//
// Square has no "set the price to $5" discount, only amount-off and
// percent-off, and the beers on a happy hour rarely share a regular price.
// So the beers are grouped by how much comes off each one -- $1.50 off a
// $6.50 pint, $3 off an $8 one -- and each group gets a fixed-amount
// discount, a product set naming those beers' pours, and a pricing rule tying
// the two together. Rules created through the API apply automatically: the
// bartender rings a pint as usual and the register takes the discount off.
//
// Square runs the schedule. Every rule points at time periods -- one per
// happy hour day, 3pm for two hours, weekly -- so the register switches the
// discount on and off by itself and Kit pushes nothing at 3pm or 5pm. The
// objects stand all week and are updated in place, never deleted (see
// happy_hour_square_objects.go). Deleting them at the end of happy hour made
// the register drop the discount from pints already rung on open tabs: on
// 2026-12-18 every tab opened before 5pm and touched after it went back to
// full price.
//
// Kit pushes when the setting changes, retries a failed push every ten
// minutes, and re-pushes once a day outside the window so a price changed in
// Square flows into the discount (see happy_hour_schedule.go).

// hhBeer is one beer resolved to the Square variation the price applies to.
type hhBeer struct {
	Name        string // as configured
	ItemName    string // as Square names it
	VariationID string
	PriceCents  int
	Currency    string
}

// hhGroup is the beers sharing one discount amount.
type hhGroup struct {
	OffCents int
	Beers    []hhBeer
}

// hhPlan is what a sync would write, and what stops it.
type hhPlan struct {
	Groups []hhGroup
	// Problems block the sync: a beer that does not match, or has no pour at
	// the happy hour size. Ringing happy hour on two of three beers while the
	// wall advertises three is worse than not ringing it.
	Problems []string
	// Notes do not block: a beer already at or under the happy hour price.
	Notes []string
}

// planHappyHour resolves the configured beers against the catalog.
func planHappyHour(h HappyHour, items []square.CatalogItem) hhPlan {
	var plan hhPlan
	byOff := map[int][]hhBeer{}
	for _, name := range h.Beers {
		item, ok := matchItem(name, items)
		if !ok {
			plan.Problems = append(plan.Problems, fmt.Sprintf(
				"%q matches no Square item by name or kitchen name%s", name, nearest(name, items)))
			continue
		}
		v, ok := findVariation(item, h.Size)
		if !ok {
			plan.Problems = append(plan.Problems, fmt.Sprintf(
				"%s has no %q variation in Square (it has %s)", item.Name, h.Size, variationNames(item)))
			continue
		}
		if v.PriceCents < 0 {
			plan.Problems = append(plan.Problems, fmt.Sprintf(
				"%s %s has no fixed price in Square, so there is nothing to discount from", item.Name, v.Name))
			continue
		}
		off := v.PriceCents - h.PriceCents
		if off <= 0 {
			plan.Notes = append(plan.Notes, fmt.Sprintf(
				"%s %s is already $%s, at or under the happy hour price; no discount needed",
				item.Name, v.Name, formatCents(v.PriceCents)))
			continue
		}
		byOff[off] = append(byOff[off], hhBeer{
			Name: name, ItemName: item.Name, VariationID: v.ID,
			PriceCents: v.PriceCents, Currency: v.Currency,
		})
	}
	offs := make([]int, 0, len(byOff))
	for off := range byOff {
		offs = append(offs, off)
	}
	sort.Ints(offs)
	for _, off := range offs {
		plan.Groups = append(plan.Groups, hhGroup{OffCents: off, Beers: byOff[off]})
	}
	return plan
}

func matchItem(name string, items []square.CatalogItem) (square.CatalogItem, bool) {
	key := nameKey(name)
	for _, it := range items {
		if nameKey(it.Name) == key || (it.KitchenName != "" && nameKey(it.KitchenName) == key) {
			return it, true
		}
	}
	return square.CatalogItem{}, false
}

func findVariation(item square.CatalogItem, size string) (square.CatalogVariation, bool) {
	for _, v := range item.Variations {
		if nameKey(v.Name) == nameKey(size) {
			return v, true
		}
	}
	return square.CatalogVariation{}, false
}

func variationNames(item square.CatalogItem) string {
	names := make([]string, len(item.Variations))
	for i, v := range item.Variations {
		names[i] = v.Name
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// nearest suggests catalog names sharing a word with an unmatched beer, so a
// rename is a glance rather than a search through the catalog.
func nearest(name string, items []square.CatalogItem) string {
	words := strings.Fields(nameKey(name))
	var hits []string
	for _, it := range items {
		for _, w := range words {
			if len(w) > 3 && strings.Contains(nameKey(it.Name), w) {
				hits = append(hits, it.Name)
				break
			}
		}
	}
	if len(hits) == 0 {
		return ""
	}
	if len(hits) > 3 {
		hits = hits[:3]
	}
	return " (closest: " + strings.Join(hits, ", ") + ")"
}

// describePlan writes what Square rings while happy hour is on, beer by beer.
func describePlan(h HappyHour, plan hhPlan, b *strings.Builder) {
	for _, g := range plan.Groups {
		for _, beer := range g.Beers {
			fmt.Fprintf(b, "  %s %s: $%s → $%s ($%s off)\n", beer.ItemName, h.Size,
				formatCents(beer.PriceCents), h.Price(), formatCents(g.OffCents))
		}
	}
	for _, n := range plan.Notes {
		fmt.Fprintf(b, "  note: %s\n", n)
	}
	for _, p := range plan.Problems {
		fmt.Fprintf(b, "  PROBLEM: %s\n", p)
	}
}

// hhOutcome is what a push leaves to record. ids is every standing object
// Square holds for happy hour afterwards, so the next push updates them.
type hhOutcome struct {
	ok     bool
	record bool
	ids    []string
}

// SyncHappyHour makes Square match the happy hour setting, or with apply
// false only reports what Square would ring. The log is the whole story,
// Square's own error text included, because the settings page shows it
// verbatim.
func (a *App) SyncHappyHour(ctx context.Context, tenantID uuid.UUID, apply bool) (string, bool) {
	state, err := LoadHappyHour(ctx, a.pool, tenantID)
	if err != nil {
		return "FAILED: " + err.Error(), false
	}
	return a.pushHappyHour(ctx, tenantID, state, !apply)
}

// reconcileHappyHour is the every-minute check: push when the setting has
// changed since the last push, and once a day to pick up price changes. A
// push that failed is retried after retryFailedPush rather than every minute,
// so a token without permission produces one log entry every few minutes, not
// sixty an hour. While it waits it still reports the failure, so the job
// reads as failing throughout rather than flickering clean between retries --
// the scheduler alerts on the change.
func (a *App) reconcileHappyHour(ctx context.Context, tenantID uuid.UUID) error {
	state, err := LoadHappyHour(ctx, a.pool, tenantID)
	if err != nil || !state.Configured {
		return err
	}
	key := state.squareKey()
	if state.SyncedHash == key {
		if !state.SyncOK && state.SyncedAt != nil && timeNow().Sub(*state.SyncedAt) < retryFailedPush {
			return errors.New(state.SyncLog)
		}
		if state.SyncOK && !a.dueForRefresh(ctx, tenantID, state) {
			return nil
		}
	}
	if state.SyncedAt == nil && key == "off" && len(state.SquareIDs) == 0 {
		return nil // never pushed and nothing to expire: Square is already right
	}
	log, ok := a.pushHappyHour(ctx, tenantID, state, false)
	if !ok {
		return errors.New(log)
	}
	return nil
}

// dueForRefresh is the daily re-push. The setting is unchanged, but a beer's
// price in Square may not be, and the discount is sized from it. It waits
// until happy hour is over, so the rules are not rewritten under the bar.
func (a *App) dueForRefresh(ctx context.Context, tenantID uuid.UUID, state *HappyHourState) bool {
	if state.squareKey() == "off" || state.SyncedAt == nil || timeNow().Sub(*state.SyncedAt) < refreshAfter {
		return false
	}
	return !state.OnAt(timeNow(), a.tenantLocation(ctx, tenantID))
}

const (
	// retryFailedPush is how long a failed push waits before the minute
	// check tries it again. The Sync button does not wait.
	retryFailedPush = 10 * time.Minute
	// refreshAfter is how stale a good push gets before it is redone.
	refreshAfter = 20 * time.Hour
)

// pushHappyHour brings Square to the setting, and records the result.
func (a *App) pushHappyHour(ctx context.Context, tenantID uuid.UUID, state *HappyHourState, preview bool) (string, bool) {
	var log strings.Builder
	out, err := a.push(ctx, tenantID, state, preview, &log)
	if err != nil {
		fmt.Fprintf(&log, "\nFAILED: %v\n", err)
		if errors.Is(err, square.ErrMissingScope) {
			log.WriteString("\nKit's Square token cannot edit the catalog. Add the ITEMS_READ and " +
				"ITEMS_WRITE permissions to the token (or paste a production access token, which " +
				"carries every permission) under Integrations → Square, then sync again.\n")
		}
		out.ok = false
	}
	text := strings.TrimRight(log.String(), "\n")
	if !preview && out.record {
		if rerr := RecordHappyHourSync(ctx, a.pool, tenantID, out.ids, state.squareKey(), text, out.ok); rerr != nil {
			text += "\n\nCould not record this sync: " + rerr.Error()
			out.ok = false
		}
	}
	return text, out.ok
}

func (a *App) push(ctx context.Context, tenantID uuid.UUID, state *HappyHourState, preview bool, log *strings.Builder) (hhOutcome, error) {
	if !state.Configured {
		log.WriteString("No happy hour is set up yet, so there is nothing to send to Square.\n")
		return hhOutcome{}, nil
	}
	fail := hhOutcome{record: true, ids: state.SquareIDs}
	client, err := square.Instance().LoadClient(ctx, tenantID)
	if err != nil {
		return fail, fmt.Errorf("connecting to Square: %w", err)
	}
	var groups []hhGroup
	if state.squareKey() == "off" {
		log.WriteString("Happy hour has no schedule to run (switched off, or no beers), so Square's " +
			"happy hour rules are set to expired.\n")
	} else {
		plan, err := a.planFromCatalog(ctx, client, state.Config, log)
		if err != nil || len(plan.Problems) > 0 {
			return fail, err
		}
		groups = plan.Groups
	}
	standing, err := loadStanding(ctx, client, state.SquareIDs)
	if err != nil {
		return fail, err
	}
	today := timeNow().In(a.tenantLocation(ctx, tenantID))
	objs := standingObjects(state.Config, groups, standing, today)
	switch {
	case preview:
		fmt.Fprintf(log, "\nPreview only; nothing was sent to Square (a sync would write %d objects).\n", len(objs))
		return hhOutcome{ok: true}, nil
	case len(objs) == 0:
		log.WriteString("Square already has nothing to change.\n")
		return hhOutcome{ok: true, record: true, ids: standing.ids()}, nil
	}
	return upsertStanding(ctx, client, objs, standing, log)
}

// planFromCatalog reads the catalog and logs what Square rings. A plan with
// problems is logged and sent nowhere; the rules Square has keep running.
func (a *App) planFromCatalog(ctx context.Context, client *square.Client, h HappyHour, log *strings.Builder) (hhPlan, error) {
	fmt.Fprintf(log, "Square runs happy hour by itself: %s %s–%s.\n",
		describeDays(h.Days), clockLabel(h.Start), clockLabel(h.End))
	log.WriteString("Reading the Square catalog… ")
	items, err := client.ListCatalogItems(ctx)
	if err != nil {
		log.WriteString("failed.\n")
		return hhPlan{}, fmt.Errorf("reading the catalog: %w", err)
	}
	fmt.Fprintf(log, "%d items.\n\nDuring happy hour, Square rings:\n", len(items))
	plan := planHappyHour(h, items)
	describePlan(h, plan, log)
	switch {
	case len(plan.Problems) > 0:
		log.WriteString("\nNothing was sent to Square. Fix the beer names above (in the happy hour " +
			"setting, or in Square) and sync again. Square keeps ringing the last good happy hour.\n")
	case len(plan.Groups) == 0:
		log.WriteString("\nEvery beer is already at or under the happy hour price; Square's happy " +
			"hour rules are set to expired.\n")
	}
	return plan, nil
}

// upsertStanding writes the batch and returns every object now standing.
func upsertStanding(ctx context.Context, client *square.Client, objs []map[string]any,
	standing hhStanding, log *strings.Builder,
) (hhOutcome, error) {
	fmt.Fprintf(log, "\nUpdating happy hour in Square… ")
	mapping, err := client.BatchUpsertCatalog(ctx, uuid.NewString(), objs)
	if err != nil {
		log.WriteString("failed. Square still has the previous happy hour.\n")
		return hhOutcome{record: true, ids: standing.ids()}, err
	}
	ids := standing.ids()
	for _, id := range mapping {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	fmt.Fprintf(log, "done, %d objects written, %d created.\n", len(objs), len(mapping))
	return hhOutcome{ok: true, record: true, ids: ids}, nil
}

// tenantLocation is the workspace's timezone, which the wall's window and
// Square's start date are both read in. A workspace without one falls back to
// UTC and says so in the logs rather than guessing.
func (a *App) tenantLocation(ctx context.Context, tenantID uuid.UUID) *time.Location {
	tenant, err := models.GetTenantByID(ctx, a.pool, tenantID)
	if err != nil || tenant == nil {
		return time.UTC
	}
	return locationOf(tenant.Timezone)
}

func locationOf(tz string) *time.Location {
	if tz == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return loc
}
