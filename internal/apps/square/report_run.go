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
	Cols   []reportCol
	Rows   []reportRow
}

// FetchReport runs a report against Square and returns every row.
func (c *Client) FetchReport(ctx context.Context, p ReportParams) (*Report, error) {
	spec, ok := reportSpecs[p.Kind]
	if !ok {
		return nil, fmt.Errorf("unknown report %q", p.Kind)
	}
	rows, err := c.LoadReport(ctx, spec.query(p))
	if err != nil {
		return nil, err
	}
	rep := &Report{Params: p, Cols: spec.Cols}
	for _, r := range rows {
		row, err := spec.readRow(r)
		if err != nil {
			return nil, err
		}
		rep.Rows = append(rep.Rows, row)
	}
	if spec.Granular {
		rep.collapse(p.Granularity)
	}
	rep.sortRows()
	return rep, nil
}

// query builds the Cube query. Granular reports always ask for the day
// dimension; the month and total views are sums over those rows.
func (s reportSpec) query(p ReportParams) reportingQuery {
	q := reportingQuery{
		Segments: s.Segments,
		TimeDimensions: []reportingTimeDimension{
			{Dimension: s.TimeDim, DateRange: dateRange(p.Start, p.End.AddDate(0, 0, -1))},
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
			if c.Abs {
				cents = abs64(cents)
			}
			out[i].N = float64(cents)
		case colCount, colQty:
			v := rowFloat(r, c.Member)
			if c.Abs {
				v = math.Abs(v)
			}
			out[i].N = v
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
	groups := map[string]reportRow{}
	var order []string
	for _, row := range r.Rows {
		row = append(reportRow(nil), row...)
		switch {
		case gran == granMonth && len(row[di].S) >= 7:
			row[di].S = row[di].S[:7]
		case gran == granTotal:
			row[di].S = ""
		}
		key := r.keyOf(row)
		if g, ok := groups[key]; ok {
			for i, c := range r.Cols {
				if c.Kind != colText {
					g[i].N += row[i].N
				}
			}
			continue
		}
		groups[key] = row
		order = append(order, key)
	}
	r.Rows = r.Rows[:0]
	for _, k := range order {
		r.Rows = append(r.Rows, groups[k])
	}
	if gran == granTotal {
		r.dropDate(di)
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
