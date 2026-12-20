package square

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// reportInlineRows is how many rows a reply carries before it turns into a
// summary. A month of daily sales is about thirty; an item mix is hundreds.
const reportInlineRows = 40

// cellText prints one value.
func cellText(c reportCol, v cell) string {
	switch c.Kind {
	case colText:
		return v.S
	case colMoney:
		return fmt.Sprintf("%.2f", v.N/100)
	case colCount:
		return strconv.FormatInt(int64(v.N+0.5), 10)
	case colQty:
		return strconv.FormatFloat(v.N, 'f', -1, 64)
	}
	return ""
}

// CSV renders every row, header first. Money is in dollars to the cent.
func (r *Report) CSV() ([]byte, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	head := make([]string, len(r.Cols))
	for i, c := range r.Cols {
		head[i] = c.Name
	}
	if err := w.Write(head); err != nil {
		return nil, fmt.Errorf("writing report header: %w", err)
	}
	for _, row := range r.Rows {
		rec := make([]string, len(row))
		for i, v := range row {
			rec[i] = cellText(r.Cols[i], v)
		}
		if err := w.Write(rec); err != nil {
			return nil, fmt.Errorf("writing report row: %w", err)
		}
	}
	w.Flush()
	return buf.Bytes(), w.Error()
}

// Header names the report and its range.
func (r *Report) Header() string {
	p := r.Params
	b := fmt.Sprintf("Square %s report, %s to %s",
		p.Kind, p.Start.Format(time.DateOnly), p.End.AddDate(0, 0, -1).Format(time.DateOnly))
	if reportSpecs[p.Kind].Granular {
		b += ", by " + p.Granularity
	}
	if p.LocationID != "" {
		b += ", location " + p.LocationID
	}
	return b + " (amounts in dollars)"
}

// Totals sums every numeric column, for a one-line check against the books.
func (r *Report) Totals() string {
	var parts []string
	for i, c := range r.Cols {
		if c.Kind == colText {
			continue
		}
		var sum float64
		for _, row := range r.Rows {
			sum += row[i].N
		}
		parts = append(parts, c.Name+" "+cellText(c, cell{N: sum}))
	}
	return fmt.Sprintf("%d row(s). Totals: %s", len(r.Rows), strings.Join(parts, ", "))
}

// Text is the reply for a report that is not saved: the header, the rows
// (the first reportInlineRows of them) as an aligned table, then the
// totals. Both tool surfaces return exactly this.
func (r *Report) Text() string {
	if len(r.Rows) == 0 {
		return r.Header() + "\n\nNo rows: Square reports nothing for that range. If you expected sales, check the range and location."
	}
	shown := r.Rows
	if len(shown) > reportInlineRows {
		shown = shown[:reportInlineRows]
	}
	cells := make([][]string, 0, len(shown)+1)
	head := make([]string, len(r.Cols))
	for i, c := range r.Cols {
		head[i] = c.Name
	}
	cells = append(cells, head)
	for _, row := range shown {
		line := make([]string, len(row))
		for i, v := range row {
			line[i] = cellText(r.Cols[i], v)
		}
		cells = append(cells, line)
	}
	out := r.Header() + "\n\n" + alignTable(cells) + "\n" + r.Totals()
	if more := len(r.Rows) - len(shown); more > 0 {
		out += fmt.Sprintf("\n%d more row(s) not shown. Use a coarser granularity or a shorter range, "+
			"or, in an agent run, pass save_to to write every row to your workspace.", more)
	}
	return out
}

// alignTable pads columns to their widest cell.
func alignTable(cells [][]string) string {
	widths := make([]int, len(cells[0]))
	for _, line := range cells {
		for i, s := range line {
			widths[i] = max(widths[i], len([]rune(s)))
		}
	}
	var b strings.Builder
	for _, line := range cells {
		for i, s := range line {
			if i > 0 {
				b.WriteString("  ")
			}
			b.WriteString(s)
			if i < len(line)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-len([]rune(s))))
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}
