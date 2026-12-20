package square

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// reportingPath is Square's Cube-powered analytics endpoint. It is a
// different beast from the /v2 REST endpoints: the request body is a Cube
// query, a slow query answers 200 with an error sentinel rather than a
// status code, and paging is limit/offset instead of a cursor.
const reportingPath = "/reporting/v1/load"

// continueWait is the body Square returns -- with HTTP 200 -- while a query
// is still running. It must be retried with the identical request; treating
// it as success yields a silently empty report.
const continueWait = "Continue wait"

// Reporting retry budget. Square documents the cubes as refreshing about
// every 15 minutes and warns off high-frequency polling, so a slow query is
// worth waiting on rather than failing fast, but not forever -- the sync
// task carries its own deadline above this.
const (
	reportingMaxAttempts = 5
	reportingBackoffBase = 2 * time.Second
)

// reportingPageLimit is rows per request. Our widest query is one row per
// item per day; a year of history at ~35 items a day stays inside a couple
// of pages.
const reportingPageLimit = 5000

// reportingMaxRows bounds a single LoadReport call. A runaway-loop backstop
// set far above any real query, not a tuning knob.
const reportingMaxRows = 100000

// reportingTimeDimension bounds a query's date range. Granularity is
// deliberately omitted by our callers: with one, the row key becomes
// "<view>.local_reporting_timestamp.day" and carries a full timestamp,
// whereas the plain local_date dimension gives a stable bare date.
type reportingTimeDimension struct {
	Dimension   string   `json:"dimension"`
	DateRange   []string `json:"dateRange,omitempty"`
	Granularity string   `json:"granularity,omitempty"`
}

// reportingQuery is a Cube query.
//
// There is deliberately no Order field: ordering by a measure is rejected
// with a 400 ("Invalid request"), and ordering by a dimension buys nothing
// we can't do in Go over a few hundred rows. Callers sort their own results.
type reportingQuery struct {
	Measures       []string                 `json:"measures,omitempty"`
	Dimensions     []string                 `json:"dimensions,omitempty"`
	Segments       []string                 `json:"segments,omitempty"`
	Filters        []reportingFilter        `json:"filters,omitempty"`
	TimeDimensions []reportingTimeDimension `json:"timeDimensions,omitempty"`
	Limit          int                      `json:"limit,omitempty"`
	Offset         int                      `json:"offset,omitempty"`
}

// reportingFilter narrows a query to rows whose member matches.
type reportingFilter struct {
	Member   string   `json:"member"`
	Operator string   `json:"operator"`
	Values   []string `json:"values"`
}

// reportingRow is one result row: member name -> value. Values arrive as
// JSON numbers (money in major units) or strings; see toCents / rowString.
type reportingRow map[string]any

type reportingRequest struct {
	Query reportingQuery `json:"query"`
}

type reportingResponse struct {
	Data []reportingRow `json:"data"`
	// Query is the query as Square ran it. Square adds an
	// order_created_at >= <timestamp> filter of its own and echoes it here.
	Query struct {
		Filters []reportingFilter `json:"filters"`
	} `json:"query"`
	// Error carries the Continue-wait sentinel on an HTTP 200. A real
	// failure comes back as a non-2xx and is surfaced by doJSON instead.
	Error           string `json:"error"`
	LastRefreshTime string `json:"lastRefreshTime"`
}

// LoadReport runs a Cube query and returns every row, paging through
// limit/offset. It retries the Continue-wait sentinel and translates a 403
// into ErrMissingScope so a token without REPORTING_READ reads as an
// actionable message rather than a bare HTTP error. When Square's own
// order_created_at floor falls after the start of the range it logs a
// warning and returns what Square has: the syncs must keep working for an
// account whose history is shorter than their window. FetchReport, the
// agent tool's path, is the one that refuses (ErrReportTruncated).
//
// Callers whose query could reach a full page should not rely on the paging:
// with no ordering (Square rejects one) pages can repeat or skip rows.
// FetchReport splits its queries so none needs a second page.
func (c *Client) LoadReport(ctx context.Context, q reportingQuery) ([]reportingRow, error) {
	var out []reportingRow
	q.Limit = reportingPageLimit
	for q.Offset = 0; ; q.Offset += reportingPageLimit {
		page, floor, err := c.loadPage(ctx, q)
		if err != nil {
			return nil, err
		}
		if start := queryStart(q); !floor.IsZero() && floor.After(start) && q.Offset == 0 {
			slog.Warn("square reporting data starts after the requested range",
				"orders_from", floor.UTC().Format(time.RFC3339), "range_start", start.Format(time.DateOnly))
		}
		out = append(out, page...)
		if len(page) < reportingPageLimit {
			return out, nil
		}
		if len(out) >= reportingMaxRows {
			return nil, fmt.Errorf("square reporting query returned more than %d rows", reportingMaxRows)
		}
	}
}

// ErrReportTruncated (from FetchReport) means Square's injected order_created_at floor lands
// inside the requested range, so the result silently misses the orders
// before it and would read as a quiet period.
var ErrReportTruncated = errors.New("square's data starts after the requested range")

// queryStart is the first day a query asks for, read as UTC midnight (the
// date range carries no zone), used only for the warning above. The zero
// time when it has none.
func queryStart(q reportingQuery) time.Time {
	for _, td := range q.TimeDimensions {
		if len(td.DateRange) > 0 {
			if t, err := time.Parse("2006-01-02T15:04:05.000", td.DateRange[0]); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

// injectedFloor finds Square's order_created_at lower bound among the
// echoed filters.
func injectedFloor(fs []reportingFilter) (time.Time, bool) {
	for _, f := range fs {
		if !strings.HasSuffix(f.Member, "order_created_at") || len(f.Values) == 0 {
			continue
		}
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.000", "2006-01-02"} {
			if t, err := time.Parse(layout, f.Values[0]); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

// loadPage issues one request, waiting out Continue-wait responses. It
// returns the rows and Square's injected floor (zero if none was echoed).
func (c *Client) loadPage(ctx context.Context, q reportingQuery) ([]reportingRow, time.Time, error) {
	for attempt := range reportingMaxAttempts {
		var resp reportingResponse
		err := c.doJSON(ctx, http.MethodPost, reportingPath, reportingRequest{Query: q}, &resp)
		if err != nil {
			var apiErr *APIError
			if asAPIError(err, &apiErr) && apiErr.IsForbidden() {
				return nil, time.Time{}, fmt.Errorf("%w (REPORTING_READ): %s", ErrMissingScope, apiErr.Body)
			}
			return nil, time.Time{}, fmt.Errorf("loading square report: %w", err)
		}
		if resp.Error != continueWait {
			if resp.Error != "" {
				return nil, time.Time{}, fmt.Errorf("square reporting error: %s", resp.Error)
			}
			floor, _ := injectedFloor(resp.Query.Filters)
			return resp.Data, floor, nil
		}
		slog.Debug("square reporting continue-wait", "attempt", attempt+1)
		if err := sleepCtx(ctx, reportingBackoffBase<<attempt); err != nil {
			return nil, time.Time{}, err
		}
	}
	return nil, time.Time{}, fmt.Errorf("square reporting query still running after %d attempts", reportingMaxAttempts)
}

// sleepCtx waits for d, returning early if the context is cancelled.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
