package menu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

// SourceUntappd is the only upstream this app knows how to read.
const SourceUntappd = "untappd"

// tapParseVersion is bumped whenever the parse produces a DIFFERENT tap list
// from the same bytes -- a new field, a changed selector, a fixed mapping.
//
// It exists because the cheap exit below compares the upstream bytes against
// what we stored and skips the parse when they match, which silently assumes
// the parse is the same parse that wrote the stored payload. It is not, after
// a deploy that changes it: the bytes are identical, the sync exits early, and
// the new field never reaches the payload. The board goes on rendering the old
// shape until Untappd happens to edit the page -- which it does often, so this
// looks fine in testing and then does not happen for a quiet board.
//
// The "New" badge shipped exactly that way: correct everywhere it was tested,
// and invisible in production, because every tenant's stored hash still
// matched. Folding the version into the stored hash makes a parser change
// invalidate every tenant's hash once, on the first sync after the deploy.
//
//	1 -> the original scrape
//	2 -> added_at, for the "New" badge
const tapParseVersion = 2

// storedHash is what goes in source_hash: the upstream bytes plus the parse
// that read them, so "nothing changed" means both.
func storedHash(bodyHash string) string {
	return fmt.Sprintf("%s.v%d", bodyHash, tapParseVersion)
}

// SyncResult is what one pull did, for the tool output and the logs.
type SyncResult struct {
	Taps    int
	Changed bool
	Err     error
}

// FreshFor is how long a pulled tap list is trusted before the next request
// triggers another look upstream.
//
// Sixty seconds is a compromise between two costs that only exist while
// someone is looking. A keg blowing is noticed by whoever is pouring, so a
// screen a minute behind is indistinguishable from live to a customer; and a
// minute is long enough that a wall of screens all polling cannot turn into a
// wall of requests at Untappd.
const FreshFor = 60 * time.Second

// refreshTimeout bounds how long a page render will wait on Untappd. Past
// this the stored tap list is served instead. A board a few minutes stale is
// a small problem; a blank screen in a full taproom is not.
const refreshTimeout = 8 * time.Second

// pulls coalesces concurrent refreshes. Several screens plus their version
// polls can land in the same second, and without this each would open its own
// request to Untappd for the identical answer.
var pulls singleflight.Group

// squareRuns does the same for the Square check run outside the nightly job
// (see squareNow).
var squareRuns singleflight.Group

// EnsureFresh returns the board, pulling from upstream first when the stored
// copy has gone stale.
//
// This is deliberately lazy rather than scheduled. The screens are switched
// off overnight, so a cron would spend most of its runs fetching a menu
// nobody is looking at — and the moment a screen does come on, a schedule is
// exactly the wrong thing, because the answer is up to a full interval old.
// Fetching when asked makes the cost track the watching.
//
// A refresh failure is never fatal: the stored board is returned and the
// error recorded, so an Untappd outage makes the wall go stale rather than
// dark.
func (a *App) EnsureFresh(ctx context.Context, tenantID uuid.UUID, row *BoardRow) *BoardRow {
	if row == nil || row.SourceKind == "" {
		return row // hand-set tap list: nothing upstream to ask
	}
	if row.SyncedAt != nil && time.Since(*row.SyncedAt) < FreshFor {
		return row
	}

	fresh, _, _ := pulls.Do(tenantID.String(), func() (any, error) {
		// Detached from the caller's deadline so one abandoned request does
		// not cancel a pull the next caller is about to wait on.
		pullCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
		defer cancel()

		if res := a.syncBoard(pullCtx, tenantID, row); res.Err != nil {
			slog.Warn("menu refresh failed, serving stored board",
				"tenant_id", tenantID, "error", res.Err)
			return row, nil
		}
		updated, err := GetBoard(pullCtx, a.pool, tenantID)
		if err != nil || updated == nil {
			return row, nil
		}
		return updated, nil
	})

	if b, ok := fresh.(*BoardRow); ok && b != nil {
		return b
	}
	return row
}

// syncBoard pulls one board's tap list and merges it into the stored payload.
//
// Merge, not replace: only `taps` has an upstream. The wordmark, the footer
// rules and the rotating panels are presentation with no source to restore
// them from, so a sync that overwrote the whole document would silently
// delete work on every refresh.
func (a *App) syncBoard(ctx context.Context, tenantID uuid.UUID, row *BoardRow) SyncResult {
	var res SyncResult

	if row.SourceKind != SourceUntappd {
		res.Err = fmt.Errorf("unknown source kind %q", row.SourceKind)
		a.stampError(ctx, tenantID, res.Err)
		return res
	}

	body, bodyHash, err := FetchUntappdBody(ctx, untappdClient(), row.SourceID)
	if err != nil {
		res.Err = err
		a.stampError(ctx, tenantID, err)
		return res
	}
	hash := storedHash(bodyHash)

	// The cheap exit, and the reason a one-minute schedule is reasonable.
	if hash == row.SourceHash {
		if err := TouchSynced(ctx, a.pool, tenantID, hash); err != nil {
			slog.Warn("touching menu sync", "tenant_id", tenantID, "error", err)
		}
		return res
	}

	taps := ParseUntappdBoard(body)
	if len(taps) < minPlausibleTaps {
		res.Err = fmt.Errorf("%w: got %d from board %s",
			ErrScrapeImplausible, len(taps), row.SourceID)
		a.stampError(ctx, tenantID, res.Err)
		return res
	}
	res.Taps = len(taps)

	// The printed menu reads the same pull: every pour of every beer actually
	// pouring, which the wall's one price per tap cannot be turned back into.
	// Saving it here is what lets paper print without a sync step of its own.
	if err := SavePrintRows(ctx, a.pool, tenantID, OnTapOnly(ParseBeers(body)), ""); err != nil {
		slog.Warn("saving printed menu rows", "tenant_id", tenantID, "error", err)
	}

	board, err := ParseBoard(row.Payload)
	if err != nil {
		// A board whose stored payload no longer parses still has a usable
		// upstream, so rebuild around the taps rather than refusing forever.
		slog.Warn("menu payload unparseable, rebuilding from source",
			"tenant_id", tenantID, "error", err)
		board = &Board{}
	}
	back := addedTaps(board.Taps, taps)
	board.Taps = taps

	if err := board.Validate(); err != nil {
		res.Err = err
		a.stampError(ctx, tenantID, err)
		return res
	}

	payload, err := json.Marshal(board)
	if err != nil {
		res.Err = fmt.Errorf("encoding synced board: %w", err)
		a.stampError(ctx, tenantID, res.Err)
		return res
	}

	// The upstream page moved but the taps we care about did not — Untappd
	// re-renders with a new checkin count or timestamp constantly. Record the
	// new hash so the next tick exits cheaply, but leave updated_at alone so
	// it keeps meaning "when the tap list last actually changed".
	if bytes.Equal(normalizeJSON(row.Payload), normalizeJSON(payload)) {
		if err := TouchSynced(ctx, a.pool, tenantID, hash); err != nil {
			slog.Warn("touching menu sync", "tenant_id", tenantID, "error", err)
		}
		return res
	}
	if err := SaveSyncedTaps(ctx, a.pool, tenantID, payload, hash); err != nil {
		res.Err = err
		return res
	}
	a.pruneEightySix(ctx, tenantID, taps)
	a.retireStandIns(ctx, tenantID, taps)
	res.Changed = true
	if len(back) > 0 {
		// A beer put back on Untappd during service is being poured now, so
		// Square follows now rather than at 4am. Off the pull: a page render
		// is waiting on this sync, and the check takes several Square calls.
		go a.squareNow(context.WithoutCancel(ctx), tenantID, "square check after a beer came back on the board")
	}
	return res
}

// addedTaps is the names in next that prev did not have: a new beer, or one
// back on the board after it was taken off.
func addedTaps(prev, next []Tap) []string {
	had := make(map[string]bool, len(prev))
	for _, t := range prev {
		had[nameKey(t.Name)] = true
	}
	var added []string
	for _, t := range next {
		if k := nameKey(t.Name); !had[k] {
			had[k] = true
			added = append(added, t.Name)
		}
	}
	return added
}

func (a *App) stampError(ctx context.Context, tenantID uuid.UUID, cause error) {
	if err := RecordSyncError(ctx, a.pool, tenantID, cause.Error()); err != nil {
		slog.Warn("recording menu sync error", "tenant_id", tenantID, "error", err)
	}
}

// normalizeJSON re-encodes so a comparison is about content rather than key
// order or whitespace from whoever wrote the row last.
func normalizeJSON(raw []byte) []byte {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}

// SetSource points the menu at an upstream and immediately pulls once, so
// configuring it is also the test that it works.
func (a *App) SetSource(ctx context.Context, tenantID uuid.UUID, kind, sourceID string) (*BoardRow, SyncResult, error) {
	if kind != SourceUntappd && kind != "" {
		return nil, SyncResult{}, fmt.Errorf("unknown source %q (want %q)", kind, SourceUntappd)
	}
	row, err := SetBoardSource(ctx, a.pool, tenantID, kind, sourceID)
	if err != nil {
		return nil, SyncResult{}, err
	}
	if kind == "" {
		return row, SyncResult{}, nil
	}
	return row, a.syncBoard(ctx, tenantID, row), nil
}
