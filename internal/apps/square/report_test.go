package square

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// fixtureRows is what the fake Square answers for each view. The dates are
// built from "now", never typed in.
func fixtureRows(day1, day2 string) map[string][]map[string]any {
	return map[string][]map[string]any{
		"Sales": {
			{"Sales.location_id": "L1", "Sales.location_name": "Taproom", "Sales.local_date": day2,
				"Sales.top_line_product_sales": 200.5, "Sales.discounts_amount": -10.0, "Sales.comps_amount": -5.0,
				"Sales.itemized_returns": 0.0, "Sales.net_sales": 185.5, "Sales.sales_tax_amount": 17.25,
				"Sales.tips_amount": 30.1, "Sales.total_collected_amount": 232.85, "Sales.order_count": 9.0,
				"Sales.local_day_of_week": "Tuesday", "Sales.local_hour": 17.0},
			{"Sales.location_id": "L1", "Sales.location_name": "Taproom", "Sales.local_date": day1,
				"Sales.top_line_product_sales": 100.25, "Sales.discounts_amount": -2.5, "Sales.comps_amount": 0.0,
				"Sales.itemized_returns": 1.0, "Sales.net_sales": 96.75, "Sales.sales_tax_amount": 8.0,
				"Sales.tips_amount": 12.0, "Sales.total_collected_amount": 116.75, "Sales.order_count": 4.0,
				"Sales.local_day_of_week": "Monday", "Sales.local_hour": 9.0},
		},
		"ProductMixReport": {
			{"ProductMixReport.location_id": "L1", "ProductMixReport.local_date": day1, "ProductMixReport.category_name": "Beer",
				"ProductMixReport.item_name": "Pale", "ProductMixReport.item_variation_name": "16oz",
				"ProductMixReport.items_sold_quantity": 10.0, "ProductMixReport.gross_sales": 60.0, "ProductMixReport.net_sales": 55.5},
			{"ProductMixReport.location_id": "L1", "ProductMixReport.local_date": day1, "ProductMixReport.category_name": "Beer",
				"ProductMixReport.item_name": "Pale", "ProductMixReport.item_variation_name": "16oz",
				"ProductMixReport.items_sold_quantity": 5.0, "ProductMixReport.gross_sales": 30.0, "ProductMixReport.net_sales": 27.25},
		},
		"DiscountsAndComps": {
			{"_date": day1, "DiscountsAndComps.discount_name": "Regular", "DiscountsAndComps.discount_amount": -12.5,
				"DiscountsAndComps.discount_amount_sales_only": -12.0, "DiscountsAndComps.discount_amount_returns_only": -0.5,
				"DiscountsAndComps.comp_reason": "Spill", "DiscountsAndComps.comp_amount_sales_only": -7.0,
				"DiscountsAndComps.comps_applied_count": 2.0},
		},
	}
}

func twoDays() (string, string) {
	d := time.Now().AddDate(0, 0, -10)
	return d.Format(time.DateOnly), d.AddDate(0, 0, 1).Format(time.DateOnly)
}

func rangeArgs() (start, end string) {
	now := time.Now()
	return now.AddDate(0, 0, -30).Format(time.DateOnly), now.AddDate(0, 0, -1).Format(time.DateOnly)
}

func TestSalesReport_Kinds(t *testing.T) {
	d1, d2 := twoDays()
	w := newReportWorld(t, fixtureRows(d1, d2))
	start, end := rangeArgs()
	admin := w.caller(w.tenant, w.admin)

	t.Run("sales by day", func(t *testing.T) {
		rep, err := w.app.SalesReport(context.Background(), admin, reportInput{Report: "sales", Start: start, End: end})
		if err != nil {
			t.Fatal(err)
		}
		q := w.fake.lastQuery(t)
		if q.TimeDimensions[0].Dimension != tdSales || len(q.Filters) != 0 || len(q.Segments) != 0 {
			t.Errorf("query = %+v", q)
		}
		// The end date is exclusive: Square is asked up to the day before
		// it, one query per calendar month, the first starting at start.
		want := dateRange(mustDate(t, start), mustDate(t, end).AddDate(0, 0, -1))
		if got := w.fake.qs[0].TimeDimensions[0].DateRange[0]; got != want[0] {
			t.Errorf("first window starts %v, want %v", got, want[0])
		}
		if got := q.TimeDimensions[0].DateRange[1]; got != want[1] {
			t.Errorf("last window ends %v, want %v", got, want[1])
		}
		if len(rep.Rows) != 2 || rep.Rows[0][2].S != d1 {
			t.Fatalf("rows = %+v (want sorted by date, %s first)", rep.Rows, d1)
		}
		text := rep.Text()
		for _, s := range []string{"Square sales report", "by day", "100.25", "200.50", "orders 13", "gross 300.75", "discounts 12.50"} {
			if !strings.Contains(text, s) {
				t.Errorf("text lacks %q:\n%s", s, text)
			}
		}
	})
	t.Run("sales by month sums days", func(t *testing.T) {
		rep, err := w.app.SalesReport(context.Background(), admin, reportInput{Report: "sales", Start: start, End: end, Granularity: "month"})
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Rows) != 1 || rep.Rows[0][2].S != d1[:7] || rep.Rows[0][3].N != 30075 {
			t.Errorf("rows = %+v", rep.Rows)
		}
	})
	t.Run("sales total drops the date", func(t *testing.T) {
		rep, _ := w.app.SalesReport(context.Background(), admin, reportInput{Report: "sales", Start: start, End: end, Granularity: "total", LocationID: "L1"})
		if len(rep.Rows) != 1 || rep.Cols[2].Name == dateColName {
			t.Errorf("cols=%v rows=%+v", rep.Cols, rep.Rows)
		}
		if q := w.fake.lastQuery(t); len(q.Filters) != 1 || q.Filters[0].Member != dSalesLocation || q.Filters[0].Values[0] != "L1" {
			t.Errorf("location filter = %+v", q.Filters)
		}
	})
	t.Run("item mix defaults to month", func(t *testing.T) {
		rep, err := w.app.SalesReport(context.Background(), admin, reportInput{Report: "item_mix", Start: start, End: end})
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Rows) != 1 || rep.Rows[0][5].N != 15 || rep.Rows[0][7].N != 8275 {
			t.Errorf("rows = %+v", rep.Rows)
		}
	})
	t.Run("dow hour", func(t *testing.T) {
		rep, err := w.app.SalesReport(context.Background(), admin, reportInput{Report: "dow_hour", Start: start, End: end})
		if err != nil {
			t.Fatal(err)
		}
		q := w.fake.lastQuery(t)
		if len(q.Dimensions) != 2 || q.Dimensions[0] != dSalesDOW || q.Dimensions[1] != dSalesHour {
			t.Errorf("dimensions = %v", q.Dimensions)
		}
		if rep.Rows[0][0].S != "Monday" || rep.Rows[1][0].S != "Tuesday" {
			t.Errorf("rows not in weekday order: %+v", rep.Rows)
		}
	})
	t.Run("discounts and comps use their segments and magnitudes", func(t *testing.T) {
		rep, err := w.app.SalesReport(context.Background(), admin, reportInput{Report: "discounts", Start: start, End: end})
		if err != nil {
			t.Fatal(err)
		}
		q := w.fake.lastQuery(t)
		if len(q.Segments) != 2 || q.TimeDimensions[0].Dimension != tdDiscounts {
			t.Errorf("query = %+v", q)
		}
		if rep.Rows[0][1].N != 1250 || rep.Rows[0][3].N != 50 {
			t.Errorf("discount row = %+v (want positive cents)", rep.Rows[0])
		}
		rep, err = w.app.SalesReport(context.Background(), admin, reportInput{Report: "comps", Start: start, End: end})
		if err != nil {
			t.Fatal(err)
		}
		if q := w.fake.lastQuery(t); len(q.Segments) != 1 || q.Segments[0] != "DiscountsAndComps.comps_only" {
			t.Errorf("segments = %v", q.Segments)
		}
		if rep.Rows[0][0].S != "Spill" || rep.Rows[0][4].N != 700 || rep.Rows[0][5].N != 2 {
			t.Errorf("comp row = %+v", rep.Rows[0])
		}
	})
}

func mustDate(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestReportRange(t *testing.T) {
	// 03:00 UTC on 1 March is still 28 February in Denver, so "last month"
	// there is January, not February. A past, frozen instant on purpose.
	now := time.Date(2026, 3, 1, 3, 0, 0, 0, time.UTC)
	s, e, err := reportRange("America/Denver", "", "", now)
	if err != nil || s.Format(time.DateOnly) != "2026-01-01" || e.Format(time.DateOnly) != "2026-02-01" {
		t.Errorf("denver default = %v..%v (%v)", s, e, err)
	}
	s, e, _ = reportRange("UTC", "", "", now)
	if s.Format(time.DateOnly) != "2026-02-01" || e.Format(time.DateOnly) != "2026-03-01" {
		t.Errorf("utc default = %v..%v", s, e)
	}
	if s.Location().String() != "UTC" {
		t.Errorf("zone = %v", s.Location())
	}

	today := time.Now()
	day := func(n int) string { return today.AddDate(0, 0, n).Format(time.DateOnly) }
	if _, _, err := reportRange("UTC", day(-400), day(0), today); err != nil {
		t.Errorf("exactly %d days refused: %v", maxReportDays, err)
	}
	if _, _, err := reportRange("UTC", day(-401), day(0), today); err == nil || !strings.Contains(err.Error(), "400 days") {
		t.Errorf("401 days = %v", err)
	}
	for name, args := range map[string][2]string{
		"one date alone": {day(-5), ""}, "bad start": {"nope", day(0)},
		"bad end": {day(-5), "2026-13-45"}, "end before start": {day(0), day(-5)},
	} {
		if _, _, err := reportRange("UTC", args[0], args[1], today); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestParseReportParams_Validation(t *testing.T) {
	now := time.Now()
	for name, in := range map[string]reportInput{
		"unknown report":                  {Report: "profit"},
		"granularity on dow_hour":         {Report: "dow_hour", Granularity: "day"},
		"unknown granularity":             {Report: "sales", Granularity: "week"},
		"granularity on discounts":        {Report: "discounts", Granularity: "month"},
		"missing report":                  {},
		"granularity on comps (not date)": {Report: "comps", Granularity: "total"},
	} {
		if _, err := parseReportParams(in, "UTC", now); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestSalesReport_NotConnectedAndIsolation(t *testing.T) {
	d1, d2 := twoDays()
	w := newReportWorld(t, fixtureRows(d1, d2))
	other := w.newTenant("UTC") // no Square connection
	otherAdmin := w.newUser(other, "other admin", false, "admin")
	start, end := rangeArgs()
	in := reportInput{Report: "sales", Start: start, End: end}

	_, err := w.app.SalesReport(context.Background(), w.caller(other, otherAdmin), in)
	if err == nil || !strings.Contains(err.Error(), "hasn't connected Square") {
		t.Fatalf("unconnected workspace: err = %v", err)
	}
	if w.fake.calls() != 0 {
		t.Fatal("an unconnected workspace reached Square")
	}
	// The connected workspace sends its own token, and only it.
	if _, err := w.app.SalesReport(context.Background(), w.caller(w.tenant, w.admin), in); err != nil {
		t.Fatal(err)
	}
	if got := w.fake.auth[0]; got != "Bearer token-"+w.tenant.Slug {
		t.Errorf("Authorization = %q", got)
	}
	// Connect the second workspace: it sends its token, not the first's.
	w.connect(other, "token-other")
	if _, err := w.app.SalesReport(context.Background(), w.caller(other, otherAdmin), in); err != nil {
		t.Fatal(err)
	}
	if got := w.fake.auth[len(w.fake.auth)-1]; got != "Bearer token-other" {
		t.Errorf("second workspace Authorization = %q", got)
	}
	// A caller cannot name another workspace: the tenant comes from the caller.
	noCreds := &App{pool: w.pool}
	if _, err := noCreds.SalesReport(context.Background(), w.caller(w.tenant, w.admin), in); err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Errorf("no app credentials: %v", err)
	}
}

func TestSalesReport_WhoMayCall(t *testing.T) {
	d1, d2 := twoDays()
	w := newReportWorld(t, fixtureRows(d1, d2))
	start, end := rangeArgs()
	in := reportInput{Report: "sales", Start: start, End: end}

	_, err := w.app.SalesReport(context.Background(), w.caller(w.tenant, w.member), in)
	if err == nil || !strings.Contains(err.Error(), "admins") {
		t.Errorf("member: %v", err)
	}
	// A scheduled job owned by a non-admin is still a non-admin.
	job := services.NewAgentCaller(w.caller(w.tenant, w.member), "Their job")
	if _, err := w.app.SalesReport(context.Background(), job, in); err == nil {
		t.Error("a non-admin's scheduled job read sales")
	}
	if w.fake.calls() != 0 {
		t.Fatal("a refused caller reached Square")
	}
	if _, err := w.app.SalesReport(context.Background(), w.caller(w.tenant, w.agent), in); err != nil {
		t.Errorf("named agent: %v", err)
	}
	if _, err := w.app.SalesReport(context.Background(), w.caller(w.tenant, w.admin), in); err != nil {
		t.Errorf("admin: %v", err)
	}
}

// The grant is what lets an agent in: an AdminOnly tool is registered and
// visible for a named agent, but the run's grants clamp it, so an agent
// without the grant neither sees nor can call it, and a person who is not
// an admin never gets it.
func TestSalesReport_AgentNeedsAGrant(t *testing.T) {
	d1, d2 := twoDays()
	w := newReportWorld(t, fixtureRows(d1, d2))
	ctx := context.Background()
	has := func(caller *services.Caller, restrict ...string) bool {
		reg := tools.NewRegistry(ctx, caller, true)
		if len(restrict) > 0 {
			reg.RestrictToTools(restrict)
		}
		for _, d := range reg.DefinitionsFor(caller) {
			if d.Name == "square_sales_report" || d.Name == "square_list_shifts" {
				return true
			}
		}
		return false
	}
	agent, member, admin := w.caller(w.tenant, w.agent), w.caller(w.tenant, w.member), w.caller(w.tenant, w.admin)
	if has(member) {
		t.Error("a non-admin person sees the Square tools")
	}
	if !has(admin) {
		t.Error("an admin does not see the Square tools")
	}
	if !has(agent, "square_sales_report", "load_skill") {
		t.Error("a granted agent does not see the tool")
	}
	if has(agent, "load_skill", "get_memory") {
		t.Error("an ungranted agent sees the tool")
	}
	// And the call itself: the job policy compiled from the grants rejects it.
	reg := tools.NewRegistry(ctx, agent, true)
	ec := &tools.ExecContext{Ctx: ctx, Pool: w.pool, Tenant: w.tenant, User: w.agent}
	allowed := []string{"load_skill"}
	ec.JobPolicy = &models.Policy{AllowedTools: &allowed}
	if _, err := reg.Execute(ec, "square_sales_report", json.RawMessage(`{"report":"sales"}`)); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Errorf("ungranted call = %v", err)
	}
}

func TestSalesReport_SaveToWritesFullRowsAndReturnsOnlyASummary(t *testing.T) {
	d1, d2 := twoDays()
	w := newReportWorld(t, fixtureRows(d1, d2))
	start, end := rangeArgs()
	var savedPath string
	var saved []byte
	tools.SetWorkspaceSaver(func(_ *tools.ExecContext, path string, data []byte) (string, error) {
		savedPath, saved = path, data
		return path, nil
	})
	t.Cleanup(func() { tools.SetWorkspaceSaver(nil) })

	ec := &tools.ExecContext{Ctx: context.Background(), Pool: w.pool, Tenant: w.tenant, User: w.admin}
	input, _ := json.Marshal(map[string]any{"report": "sales", "start": start, "end": end, "save_to": "raw/sales.csv"})
	out, err := handleSalesReport(w.app)(ec, input)
	if err != nil {
		t.Fatal(err)
	}
	if savedPath != "raw/sales.csv" {
		t.Fatalf("saved to %q", savedPath)
	}
	file := string(saved)
	for _, s := range []string{"location_id,location,date,gross", "100.25", "200.50", d1, d2} {
		if !strings.Contains(file, s) {
			t.Errorf("saved file lacks %q:\n%s", s, file)
		}
	}
	for _, s := range []string{"Saved to raw/sales.csv", "CSV, 2 rows", "orders 13"} {
		if !strings.Contains(out, s) {
			t.Errorf("reply lacks %q:\n%s", s, out)
		}
	}
	for _, s := range []string{d1, d2, "Taproom", "200.50"} {
		if strings.Contains(out, s) {
			t.Errorf("reply carries row data %q:\n%s", s, out)
		}
	}
	// Without a sandbox, save_to fails and says so.
	tools.SetWorkspaceSaver(nil)
	if _, err := handleSalesReport(w.app)(ec, input); err == nil || !strings.Contains(err.Error(), "sandbox") {
		t.Errorf("save_to without a sandbox = %v", err)
	}
}

func TestSalesReport_AgentAndMCPAgree(t *testing.T) {
	d1, d2 := twoDays()
	w := newReportWorld(t, fixtureRows(d1, d2))
	start, end := rangeArgs()

	meta := squareTools[1]
	if meta.Name != "square_sales_report" || !meta.AdminOnly || meta.Effect != services.EffectRead {
		t.Fatalf("meta = %+v", meta)
	}
	props, _ := meta.Schema["properties"].(map[string]any)
	for _, k := range []string{"report", "start", "end", "granularity", "location_id", services.SaveToArg} {
		if props[k] == nil {
			t.Errorf("schema lacks %s", k)
		}
	}
	var handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
	for _, tl := range buildSquareMCPTools(w.app) {
		if tl.Tool.Name == "square_sales_report" {
			handler = tl.Handler
		}
	}
	if handler == nil {
		t.Fatal("no MCP tool")
	}
	text := func(res *mcp.CallToolResult) string {
		var b strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(mcp.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		return b.String()
	}
	args := map[string]any{"report": "sales", "start": start, "end": end}
	var req mcp.CallToolRequest
	req.Params.Arguments = args
	res, err := handler(auth.WithCaller(context.Background(), w.caller(w.tenant, w.admin)), req)
	if err != nil || res.IsError {
		t.Fatalf("mcp: %v %v", err, res)
	}
	ec := &tools.ExecContext{Ctx: context.Background(), Pool: w.pool, Tenant: w.tenant, User: w.admin}
	input, _ := json.Marshal(args)
	agentText, err := handleSalesReport(w.app)(ec, input)
	if err != nil {
		t.Fatal(err)
	}
	if text(res) != agentText {
		t.Errorf("surfaces differ:\nmcp:\n%s\nagent:\n%s", text(res), agentText)
	}
	// MCP refuses save_to, and a non-admin.
	req.Params.Arguments = map[string]any{"report": "sales", "save_to": "raw/x.csv"}
	res, _ = handler(auth.WithCaller(context.Background(), w.caller(w.tenant, w.admin)), req)
	if !res.IsError || !strings.Contains(text(res), "save_to only works inside a Kit agent's sandbox run") {
		t.Errorf("mcp save_to: %v %q", res.IsError, text(res))
	}
	req.Params.Arguments = args
	res, _ = handler(auth.WithCaller(context.Background(), w.caller(w.tenant, w.member)), req)
	if !res.IsError || !strings.Contains(text(res), "admins") {
		t.Errorf("mcp non-admin: %v %q", res.IsError, text(res))
	}
}

func TestReportText_LargeResultIsSummarised(t *testing.T) {
	rep := &Report{Params: ReportParams{Kind: reportDiscount, Start: time.Now().AddDate(0, 0, -3), End: time.Now()},
		Cols: reportSpecs[reportDiscount].Cols}
	for i := range reportInlineRows + 7 {
		rep.Rows = append(rep.Rows, reportRow{{S: "d" + string(rune('A'+i%26))}, {N: 100}, {N: 100}, {N: 0}})
	}
	text := rep.Text()
	if !strings.Contains(text, "7 more row(s) not shown") || !strings.Contains(text, "save_to") {
		t.Errorf("no overflow note:\n%s", text)
	}
	if got := strings.Count(text, "\n"); got > reportInlineRows+12 {
		t.Errorf("reply has %d lines", got)
	}
	empty := (&Report{Params: rep.Params, Cols: rep.Cols}).Text()
	if !strings.Contains(empty, "No rows") {
		t.Errorf("empty = %q", empty)
	}
}
