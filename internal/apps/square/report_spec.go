package square

// The sales report kinds the square_sales_report tool offers. Each is a
// declarative reportSpec over one Reporting API view; report_run.go turns a
// spec into a query and report_format.go renders the rows. Member names for
// the Sales and ProductMixReport views are the ones the daily sync already
// relies on (sales.go); the DiscountsAndComps ones are the members the
// month-end sales-tax work pulls by hand today.

// colKind says how a column's value is read and printed.
type colKind int

const (
	colText  colKind = iota // a dimension, printed as is
	colMoney                // money in major units, read to cents
	colCount                // a whole-number count
	colQty                  // a quantity that may be fractional
)

// reportCol is one output column.
type reportCol struct {
	Name   string
	Member string
	Kind   colKind
	// Abs prints the magnitude. Square signs discounts and comps negative
	// ("this reduced sales"); a report reads better, and sums better, as
	// positive amounts, matching DailySales.
	Abs bool
}

// reportSpec describes one report kind.
type reportSpec struct {
	Kind string
	Desc string
	// Cols are the output columns: dimensions first, then measures.
	Cols []reportCol
	// Segments are Cube segments the query always carries.
	Segments []string
	// TimeDim bounds the date range.
	TimeDim string
	// LocationMember is what the optional location filter matches.
	LocationMember string
	// Granular reports have a "date" column and honour granularity: they
	// are always queried by day and collapsed in Go.
	Granular bool
}

// Report kind names, the enum of the tool's "report" argument.
const (
	reportSales    = "sales"
	reportItemMix  = "item_mix"
	reportDowHour  = "dow_hour"
	reportDiscount = "discounts"
	reportComps    = "comps"
)

// dateColName is the name of the date column in granular reports.
const dateColName = "date"

const (
	dSalesDOW      = "Sales.local_day_of_week"
	dMixVariation  = "ProductMixReport.item_variation_name"
	tdDiscounts    = "DiscountsAndComps.local_reporting_timestamp"
	dDiscLocation  = "DiscountsAndComps.location_id"
	mDiscAmount    = "DiscountsAndComps.discount_amount"
	mDiscSalesOnly = "DiscountsAndComps.discount_amount_sales_only"
	mDiscRetOnly   = "DiscountsAndComps.discount_amount_returns_only"
	dDiscName      = "DiscountsAndComps.discount_name"
	mCompAmount    = "DiscountsAndComps.comp_amount_sales_only"
	mCompCount     = "DiscountsAndComps.comps_applied_count"
	mCompQty       = "DiscountsAndComps.comped_quantity"
	dCompReason    = "DiscountsAndComps.comp_reason"
	dCompBy        = "DiscountsAndComps.comp_executed_by_team_member_name"
	dCompFor       = "DiscountsAndComps.team_member_attributed_to_name"
	dCompItemType  = "DiscountsAndComps.item_type"
)

var reportSpecs = map[string]reportSpec{
	reportSales: {
		Kind: reportSales, Granular: true, TimeDim: tdSales, LocationMember: dSalesLocation,
		Desc: "Sales Summary lines per location: gross, discounts, comps, returns, net, tax, tips, gift cards, orders.",
		Cols: []reportCol{
			{Name: "location_id", Member: dSalesLocation},
			{Name: "location", Member: dSalesLocName},
			{Name: dateColName, Member: dSalesDate},
			{Name: "gross", Member: mSalesGross, Kind: colMoney},
			{Name: "discounts", Member: mSalesDiscounts, Kind: colMoney, Abs: true},
			{Name: "comps", Member: mSalesComps, Kind: colMoney, Abs: true},
			{Name: "returns", Member: mSalesReturns, Kind: colMoney, Abs: true},
			{Name: "net", Member: mSalesNet, Kind: colMoney},
			{Name: "tax", Member: mSalesTax, Kind: colMoney},
			{Name: "tips", Member: mSalesTips, Kind: colMoney},
			{Name: "gift_cards", Member: mSalesGiftCards, Kind: colMoney},
			{Name: "service_charges", Member: mSalesSvcCharge, Kind: colMoney},
			{Name: "collected", Member: mSalesCollected, Kind: colMoney},
			{Name: "orders", Member: mSalesOrders, Kind: colCount},
		},
	},
	reportItemMix: {
		Kind: reportItemMix, Granular: true, TimeDim: tdMix, LocationMember: dMixLocation,
		Desc: "Product mix: units, gross and net sales per category, item and variation.",
		Cols: []reportCol{
			{Name: "location_id", Member: dMixLocation},
			{Name: dateColName, Member: dMixDate},
			{Name: "category", Member: dMixCategory},
			{Name: "item", Member: dMixItem},
			{Name: "variation", Member: dMixVariation},
			{Name: "units", Member: mMixUnits, Kind: colQty},
			{Name: "gross", Member: mMixGross, Kind: colMoney},
			{Name: "net", Member: mMixNet, Kind: colMoney},
		},
	},
	reportDowHour: {
		Kind: reportDowHour, TimeDim: tdSales, LocationMember: dSalesLocation,
		Desc: "Day of week by hour of day over the whole range (Square only computes this as a range aggregate).",
		Cols: []reportCol{
			{Name: "day_of_week", Member: dSalesDOW},
			{Name: "hour", Member: dSalesHour},
			{Name: "gross", Member: mSalesGross, Kind: colMoney},
			{Name: "net", Member: mSalesNet, Kind: colMoney},
			{Name: "orders", Member: mSalesOrders, Kind: colCount},
		},
	},
	reportDiscount: {
		Kind: reportDiscount, TimeDim: tdDiscounts, LocationMember: dDiscLocation,
		Segments: []string{"DiscountsAndComps.discounts_only", "DiscountsAndComps.non_gift_cards"},
		Desc:     "Discounts by name (gift cards left out, as in the Sales view): total, on sales, on returns.",
		Cols: []reportCol{
			{Name: "discount", Member: dDiscName},
			{Name: "amount", Member: mDiscAmount, Kind: colMoney, Abs: true},
			{Name: "on_sales", Member: mDiscSalesOnly, Kind: colMoney, Abs: true},
			{Name: "on_returns", Member: mDiscRetOnly, Kind: colMoney, Abs: true},
		},
	},
	reportComps: {
		Kind: reportComps, TimeDim: tdDiscounts, LocationMember: dDiscLocation,
		Segments: []string{"DiscountsAndComps.comps_only"},
		Desc:     "Comps by reason, who entered them, who they are attributed to, and item type.",
		Cols: []reportCol{
			{Name: "reason", Member: dCompReason},
			{Name: "entered_by", Member: dCompBy},
			{Name: "attributed_to", Member: dCompFor},
			{Name: "item_type", Member: dCompItemType},
			{Name: "amount", Member: mCompAmount, Kind: colMoney, Abs: true},
			{Name: "count", Member: mCompCount, Kind: colCount},
			{Name: "quantity", Member: mCompQty, Kind: colQty},
		},
	},
}

// reportKinds lists the kinds in the order the tool schema shows them.
var reportKinds = []string{reportSales, reportItemMix, reportDowHour, reportDiscount, reportComps}

// Granularities of the granular reports.
const (
	granDay   = "day"
	granMonth = "month"
	granTotal = "total"
)
