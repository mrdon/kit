package sandbox

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The owner lease (docs/agent-sandbox.md, section 2): which Kit process
// drives a session. It lives in Postgres with the session row, so taking
// it is one atomic UPDATE and it is consistent with the row's status. A
// lease is only ever taken when it is free, already the taker's, or has
// run out; the holder renews it while it lives. Every statement is
// scoped by tenant.

// claimLease makes owner the session's owner if nobody live holds it. It
// reports false when another process's lease has not run out.
func claimLease(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID, owner string, ttl time.Duration) (bool, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE sandbox_sessions
		SET owner_id = $3, owner_expires_at = now() + $4::interval, detached_at = NULL, updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND status = 'open'
		  AND (owner_id IS NULL OR owner_id = $3 OR owner_expires_at < now())
	`, tenantID, id, owner, ttl.String())
	if err != nil {
		return false, fmt.Errorf("claiming sandbox session: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// renewLease extends owner's lease. False means the session is no longer
// owner's: it ended, or another process took it over.
func renewLease(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID, owner string, ttl time.Duration) (bool, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE sandbox_sessions SET owner_expires_at = now() + $4::interval
		WHERE tenant_id = $1 AND id = $2 AND status = 'open' AND owner_id = $3
	`, tenantID, id, owner, ttl.String())
	if err != nil {
		return false, fmt.Errorf("renewing sandbox session lease: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// releaseLease gives up owner's lease and records the session as waiting
// for its next owner. It reports whether owner held it.
func releaseLease(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID, owner string) (bool, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE sandbox_sessions
		SET owner_id = NULL, owner_expires_at = NULL, detached_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND status = 'open' AND owner_id = $3
	`, tenantID, id, owner)
	if err != nil {
		return false, fmt.Errorf("releasing sandbox session lease: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// setPending records the one request in flight on a session before it is
// sent; clearPending records that its result reached Kit.
func setPending(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID, owner, reqID, hash string) error {
	tag, err := pool.Exec(ctx, `
		UPDATE sandbox_sessions SET pending_req_id = $4, pending_req_hash = $5, updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND status = 'open' AND owner_id = $3
	`, tenantID, id, owner, reqID, hash)
	if err != nil {
		return fmt.Errorf("recording sandbox request: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errNotOwner
	}
	return nil
}

func clearPending(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID, reqID string) error {
	_, err := pool.Exec(ctx, `
		UPDATE sandbox_sessions
		SET pending_req_id = NULL, pending_req_hash = NULL, last_acked_req_id = $3, updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND pending_req_id = $3
	`, tenantID, id, reqID)
	if err != nil {
		return fmt.Errorf("acknowledging sandbox request: %w", err)
	}
	return nil
}

// openRow is what hello and resume need to know about an open session.
type openRow struct {
	SessionRow
	OwnerID     string
	OwnerLive   bool
	PendingID   string
	PendingHash string
}

const openRowCols = `id, tenant_id, run_id, runner_id, image_version, expires_at, status,
	COALESCE(owner_id, ''), COALESCE(owner_expires_at > now(), false),
	COALESCE(pending_req_id, ''), COALESCE(pending_req_hash, '')`

func scanOpenRow(row pgx.Row) (*openRow, error) {
	o := &openRow{}
	err := row.Scan(&o.ID, &o.TenantID, &o.RunID, &o.RunnerID, &o.ImageVersion, &o.ExpiresAt, &o.Status,
		&o.OwnerID, &o.OwnerLive, &o.PendingID, &o.PendingHash)
	if err != nil {
		return nil, err
	}
	return o, nil
}

// openSessionsOn lists the open sessions Kit has recorded on one runner
// of one tenant, by id.
func openSessionsOn(ctx context.Context, pool *pgxpool.Pool, tenantID, runnerID uuid.UUID) (map[uuid.UUID]*openRow, error) {
	rows, err := pool.Query(ctx, `
		SELECT `+openRowCols+` FROM sandbox_sessions
		WHERE tenant_id = $1 AND runner_id = $2 AND status = 'open'`, tenantID, runnerID)
	if err != nil {
		return nil, fmt.Errorf("listing open sandbox sessions: %w", err)
	}
	defer rows.Close()
	out := map[uuid.UUID]*openRow{}
	for rows.Next() {
		o, err := scanOpenRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning sandbox session: %w", err)
		}
		out[o.ID] = o
	}
	return out, rows.Err()
}

// openSessionForRun loads the open session of one agent run of a tenant
// (the newest, if a bug left more than one); nil if there is none.
func openSessionForRun(ctx context.Context, pool *pgxpool.Pool, tenantID, runID uuid.UUID) (*openRow, error) {
	o, err := scanOpenRow(pool.QueryRow(ctx, `
		SELECT `+openRowCols+` FROM sandbox_sessions
		WHERE tenant_id = $1 AND run_id = $2 AND status = 'open'
		ORDER BY created_at DESC LIMIT 1`, tenantID, runID))
	if err == pgx.ErrNoRows { //nolint:errorlint // pgx returns it unwrapped from Scan
		return nil, nil //nolint:nilnil // no open session is an answer, not an error
	}
	if err != nil {
		return nil, fmt.Errorf("loading the run's sandbox session: %w", err)
	}
	return o, nil
}

// loseSessionsExcept marks lost every open session recorded on a runner
// that the runner no longer holds: keep is what it reported in hello.
func loseSessionsExcept(ctx context.Context, pool *pgxpool.Pool, tenantID, runnerID uuid.UUID, keep []uuid.UUID) error {
	_, err := pool.Exec(ctx, `
		UPDATE sandbox_sessions SET status = 'lost', closed_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND runner_id = $2 AND status = 'open' AND NOT (id = ANY($3))
	`, tenantID, runnerID, keep)
	if err != nil {
		return fmt.Errorf("marking sessions lost: %w", err)
	}
	return nil
}

// ownedByAnother reports whether an open session's lease names an owner
// other than owner.
func ownedByAnother(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID, owner string) (bool, error) {
	var other bool
	err := pool.QueryRow(ctx, `
		SELECT owner_id IS NOT NULL AND owner_id <> $3 FROM sandbox_sessions
		WHERE tenant_id = $1 AND id = $2 AND status = 'open'`, tenantID, id, owner).Scan(&other)
	if err == pgx.ErrNoRows { //nolint:errorlint // pgx returns it unwrapped from Scan
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading sandbox session owner: %w", err)
	}
	return other, nil
}
