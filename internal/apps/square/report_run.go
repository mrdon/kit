package square

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ReportParams is one resolved report request. End is exclusive, both are
// calendar dates in the workspace timezone.
type ReportParams struct {
	Kind        string
	Granularity string
	LocationID  string
	Start, End  time.Time
	// RequestedEnd is the end the caller asked for when End was cut back to
	// today (a day still trading is partial); zero otherwise.
	RequestedEnd time.Time
}

// cell is one value: S for a text column, N for a numeric one (money in
// cents, so sums stay exact).
type cell struct {
	S string
	N float64
}

type reportRow []cell

// Report is a finished report: the columns and every row.
type Report struct {
	Params ReportParams
	// OrdersFrom is the order_created_at floor Square injected, when it
	// echoed one: the earliest order its data holds.
	OrdersFrom time.Time
	Cols       []reportCol
	Rows       []reportRow
}

// FetchReport runs a report against Square and returns every row. The
// range is cut into calendar months, one query each, and a month that
// still fills a page is cut again: Square rejects an ORDER clause, so
// limit/offset paging could repeat or skip rows, and no query here ever
// needs a second page. Rows from the pieces are then summed by their text
// columns, which is exact for every measure the reports use.
func (c *Client) FetchReport(ctx context.Context, p ReportParams) (*Report, error) {
	spec, ok := reportSpecs[p.Kind]
	if !ok {
		return nil, fmt.Errorf("unknown report %q", p.Kind)
	}
	rep := &Report{Params: p, Cols: spec.Cols}
	for _, w := range monthWindows(p.Start, p.End) {
		if err := c.fetchWindow(ctx, spec, p, w[0], w[1], rep); err != nil {
			return nil, err
		}
	}
	rep.mergeRows()
	rep.applyAbs()
	if spec.Granular {
		rep.collapse(p.Granularity)
	}
	rep.sortRows()
	return rep, nil
}

// monthWindows cuts [start, end) at the first of each month.
func monthWindows(start, end time.Time) [][2]time.Time {
	var out [][2]time.Time
	for s := start; s.Before(end); {
		e := time.Date(s.Year(), s.Month()+1, 1, 0, 0, 0, 0, s.Location())
		if e.After(end) {
			e = end
		}
		out = append(out, [2]time.Time{s, e})
		s = e
	}
	return out
}

// calendarDays counts the calendar days from start to end, so a window
// that crosses a clock change is not a day short.
func calendarDays(start, end time.Time) int {
	a := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	b := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	return int(b.Sub(a).Hours() / 24)
}

// fetchWindow queries [start, end) with a single page, halving the window
// while the page is full.
func (c *Client) fetchWindow(ctx context.Context, spec reportSpec, p ReportParams, start, end time.Time, rep *Report) error {
	q := spec.query(p, start, end)
	q.Limit = reportingPageLimit
	rows, floor, err := c.loadPage(ctx, q)
	if err != nil {
		return err
	}
	if !floor.IsZero() && floor.After(start) {
		return fmt.Errorf("%w: Square only has orders from %s on, the range starts %s",
			ErrReportTruncated, floor.UTC().Format(time.RFC3339), start.Format(time.RFC3339))
	}
	if len(rows) >= reportingPageLimit {
		days := calendarDays(start, end)
		if days < 2 {
			return fmt.Errorf("square returned more than %d rows for %s; narrow the report", reportingPageLimit, start.Format(time.DateOnly))
		}
		mid := start.AddDate(0, 0, days/2)
		if err := c.fetchWindow(ctx, spec, p, start, mid, rep); err != nil {
			return err
		}
		return c.fetchWindow(ctx, spec, p, mid, end, rep)
	}
	if !floor.IsZero() && (rep.OrdersFrom.IsZero() || floor.Before(rep.OrdersFrom)) {
		rep.OrdersFrom = floor
	}
	for _, r := range rows {
		row, err := spec.readRow(r)
		if err != nil {
			return err
		}
		rep.Rows = append(rep.Rows, row)
	}
	return nil
}

// query builds the Cube query. Granular reports always ask for the day
// dimension; the month and total views are sums over those rows.
func (s reportSpec) query(p ReportParams, start, end time.Time) reportingQuery {
	q := reportingQuery{
		Segments: s.Segments,
		TimeDimensions: []reportingTimeDimension{
			{Dimension: s.TimeDim, DateRange: dateRange(start, end.AddDate(0, 0, -1))},
		},
	}
	for _, c := range s.Cols {
		if c.Kind == colText {
			q.Dimensions = append(q.Dimensions, c.Member)
		} else {
			q.Measures = append(q.Measures, c.Member)
		}
	}
	if p.LocationID != "" {
		q.Filters = []reportingFilter{{Member: s.LocationMember, Operator: "equals", Values: []string{p.LocationID}}}
	}
	return q
}

func (s reportSpec) readRow(r reportingRow) (reportRow, error) {
	out := make(reportRow, len(s.Cols))
	for i, c := range s.Cols {
		switch c.Kind {
		case colText:
			out[i].S = rowString(r, c.Member)
			if c.Name == dateColName && len(out[i].S) > 10 {
				out[i].S = out[i].S[:10]
			}
		case colMoney:
			cents, err := toCents(r[c.Member])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", c.Member, err)
			}
			out[i].N = float64(cents)
		case colCount, colQty:
			out[i].N = rowFloat(r, c.Member)
		}
	}
	return out, nil
}

// collapse folds day rows into months or into one row per other-dimension
// key. A "day" report is left as queried.
func (r *Report) collapse(gran string) {
	if gran == granDay || gran == "" {
		return
	}
	di := r.dateCol()
	for i, row := range r.Rows {
		row = append(reportRow(nil), row...)
		switch {
		case gran == granMonth && len(row[di].S) >= 7:
			row[di].S = row[di].S[:7]
		case gran == granTotal:
			row[di].S = ""
		}
		r.Rows[i] = row
	}
	r.mergeRows()
	if gran == granTotal {
		r.dropDate(di)
	}
}

// applyAbs turns signed columns into magnitudes. It runs after the pieces
// of a range are summed: the magnitude of a sum is not the sum of the
// magnitudes when a month's net is a refund.
func (r *Report) applyAbs() {
	for i, c := range r.Cols {
		if !c.Abs {
			continue
		}
		for _, row := range r.Rows {
			row[i].N = math.Abs(row[i].N)
		}
	}
}

// mergeRows sums rows with the same text columns, keeping first-seen order.
func (r *Report) mergeRows() {
	groups := map[string]reportRow{}
	var order []string
	for _, row := range r.Rows {
		key := r.keyOf(row)
		if g, ok := groups[key]; ok {
			for i, c := range r.Cols {
				if c.Kind != colText {
					g[i].N += row[i].N
				}
			}
			continue
		}
		groups[key] = append(reportRow(nil), row...)
		order = append(order, key)
	}
	r.Rows = r.Rows[:0:0]
	for _, k := range order {
		r.Rows = append(r.Rows, groups[k])
	}
}

func (r *Report) dateCol() int {
	for i, c := range r.Cols {
		if c.Name == dateColName {
			return i
		}
	}
	return -1
}

func (r *Report) keyOf(row reportRow) string {
	var parts []string
	for i, c := range r.Cols {
		if c.Kind == colText {
			parts = append(parts, row[i].S)
		}
	}
	return strings.Join(parts, "\x00")
}

func (r *Report) dropDate(di int) {
	r.Cols = append(append([]reportCol(nil), r.Cols[:di]...), r.Cols[di+1:]...)
	for i, row := range r.Rows {
		r.Rows[i] = append(append(reportRow(nil), row[:di]...), row[di+1:]...)
	}
}

// sortRows orders by the text columns left to right: Square gives no order
// and rejects an ORDER clause, so sorting is ours.
func (r *Report) sortRows() {
	sort.SliceStable(r.Rows, func(a, b int) bool {
		for i, c := range r.Cols {
			if c.Kind != colText {
				continue
			}
			if x, y := r.Rows[a][i].S, r.Rows[b][i].S; x != y {
				return textLess(x, y)
			}
		}
		return false
	})
}

var weekdayOrder = map[string]int{
	"monday": 1, "tuesday": 2, "wednesday": 3, "thursday": 4, "friday": 5, "saturday": 6, "sunday": 7,
}

// textLess compares numbers numerically (hours) and weekday names in
// calendar order, falling back to plain string order.
func textLess(x, y string) bool {
	if a, err := strconv.ParseFloat(x, 64); err == nil {
		if b, err := strconv.ParseFloat(y, 64); err == nil {
			return a < b
		}
	}
	a, aok := weekdayOrder[strings.ToLower(x)]
	b, bok := weekdayOrder[strings.ToLower(y)]
	if aok && bok {
		return a < b
	}
	return x < y
}
