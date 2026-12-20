package square

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/services"
)

// maxReportDays caps a report's range. Square's cubes answer a year of day
// grain in a couple of pages; more than that is a different job.
const maxReportDays = 400

// reportInput is the tool's input, parsed the same way on both surfaces.
type reportInput struct {
	Report      string `json:"report"`
	Start       string `json:"start"`
	End         string `json:"end"`
	Granularity string `json:"granularity"`
	LocationID  string `json:"location_id"`
	SaveTo      string `json:"save_to"`
}

// reportRange resolves optional YYYY-MM-DD strings to [start, end) in tz:
// both empty means the last full calendar month, one alone is an error.
// now is a parameter so the default is testable.
func reportRange(tz, startStr, endStr string, now time.Time) (time.Time, time.Time, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil || loc == nil {
		loc = time.UTC
	}
	startStr, endStr = strings.TrimSpace(startStr), strings.TrimSpace(endStr)
	if startStr == "" && endStr == "" {
		local := now.In(loc)
		thisMonth := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc)
		return thisMonth.AddDate(0, -1, 0), thisMonth, nil
	}
	if startStr == "" || endStr == "" {
		return time.Time{}, time.Time{}, errors.New("give both start and end, or neither for last month")
	}
	start, err := time.ParseInLocation(time.DateOnly, startStr, loc)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid start date %q (want YYYY-MM-DD)", startStr)
	}
	end, err := time.ParseInLocation(time.DateOnly, endStr, loc)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid end date %q (want YYYY-MM-DD)", endStr)
	}
	if !end.After(start) {
		return time.Time{}, time.Time{}, errors.New("end date must be after start date")
	}
	if end.After(start.AddDate(0, 0, maxReportDays)) {
		return time.Time{}, time.Time{}, fmt.Errorf("range is longer than %d days; ask for it in pieces", maxReportDays)
	}
	return start, end, nil
}

// parseReportParams validates the input and resolves the dates.
func parseReportParams(in reportInput, tz string, now time.Time) (ReportParams, error) {
	spec, ok := reportSpecs[in.Report]
	if !ok {
		return ReportParams{}, fmt.Errorf("unknown report %q; choose one of %s", in.Report, strings.Join(reportKinds, ", "))
	}
	gran := strings.TrimSpace(in.Granularity)
	switch {
	case !spec.Granular && gran != "":
		return ReportParams{}, fmt.Errorf("the %s report has no granularity; leave it out", spec.Kind)
	case spec.Granular && gran == "":
		gran = granDay
		if spec.Kind == reportItemMix {
			gran = granMonth
		}
	case spec.Granular && gran != granDay && gran != granMonth && gran != granTotal:
		return ReportParams{}, fmt.Errorf("unknown granularity %q; choose day, month or total", gran)
	}
	start, end, err := reportRange(tz, in.Start, in.End, now)
	if err != nil {
		return ReportParams{}, err
	}
	rp := ReportParams{Kind: spec.Kind, Granularity: gran, LocationID: strings.TrimSpace(in.LocationID), Start: start, End: end}
	// A day still trading is a partial day that reads as a real one, so the
	// range stops at the start of today.
	local := now.In(start.Location())
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, start.Location())
	if end.After(today) {
		rp.End, rp.RequestedEnd = today, end
	}
	if !rp.End.After(rp.Start) {
		return ReportParams{}, errors.New("that range has no finished day in it: today is still trading, so Square's figures for it are partial; ask for days before today")
	}
	return rp, nil
}

// SalesReport is the shared core of both tool surfaces: it checks the
// caller may read sales figures, resolves the request and runs it against
// the workspace's own Square. The error text is written for the user.
//
// Sales figures are sensitive, so a person must be an admin; an agent may
// call the tool only because an admin granted it (the run is clamped to its
// grants), which is why a named agent passes here too.
func (a *App) SalesReport(ctx context.Context, caller *services.Caller, in reportInput) (*Report, error) {
	if caller == nil || (!caller.IsAdmin && !caller.AgentUser) {
		return nil, errors.New("only workspace admins can read Square sales reports")
	}
	if err := services.CheckAgentByGrant(ctx, caller); err != nil {
		return nil, err
	}
	p, err := parseReportParams(in, caller.Timezone, time.Now())
	if err != nil {
		return nil, err
	}
	c, err := a.LoadClient(ctx, caller.TenantID)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotConfigured):
			return nil, errors.New("this workspace hasn't connected Square yet; configure the Square integration first")
		case errors.Is(err, ErrNotReady):
			return nil, errors.New("the Square app credentials aren't configured on this server")
		}
		return nil, err
	}
	rep, err := c.FetchReport(ctx, p)
	if err != nil {
		if errors.Is(err, ErrMissingScope) {
			return nil, errors.New("the Square token is missing the REPORTING_READ permission; reconnect Square with a token that has it")
		}
		return nil, err
	}
	return rep, nil
}
