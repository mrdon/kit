package sandbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
)

// Runner is a runners row.
type Runner struct {
	ID           uuid.UUID
	TenantID     uuid.UUID
	Name         string
	Hostname     string
	PublicKey    []byte // nil until the registration token is redeemed
	Labels       []string
	MaxSessions  int
	Version      string
	RegisteredAt *time.Time
	LastSeenAt   *time.Time
	RevokedAt    *time.Time
	CreatedAt    time.Time
	// TokenExpiresAt is when a pending runner's registration token
	// lapses; nil once redeemed or if the token row is gone.
	TokenExpiresAt *time.Time
}

// Session status values (sandbox_sessions.status).
const (
	statusOpen   = "open"
	statusClosed = "closed"
	statusLost   = "lost"
	// statusExpired: Kit's own timer found the session past expires_at.
	statusExpired = "expired"
)

const runnerCols = `r.id, r.tenant_id, r.name, r.hostname, r.public_key, r.labels, r.max_sessions,
	r.version, r.registered_at, r.last_seen_at, r.revoked_at, r.created_at`

func scanRunner(row pgx.Row, extra ...any) (*Runner, error) {
	r := &Runner{}
	dest := append([]any{
		&r.ID, &r.TenantID, &r.Name, &r.Hostname, &r.PublicKey, &r.Labels, &r.MaxSessions,
		&r.Version, &r.RegisteredAt, &r.LastSeenAt, &r.RevokedAt, &r.CreatedAt,
	}, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	return r, nil
}

// errNameTaken is returned when a live runner already has the name.
var errNameTaken = errors.New("a runner with that name already exists")

// createPendingRunner stores a registration token and the runner row it
// will fill in, in one transaction. Everything Kit decides about the
// runner (tenant, name, labels, session limit) is fixed here.
func createPendingRunner(ctx context.Context, pool *pgxpool.Pool, r Runner, userID uuid.UUID, tokenHash string, expires time.Time) (*Runner, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("starting transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	var tokenID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO api_tokens (tenant_id, user_id, kind, label, token_hash, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id
	`, r.TenantID, userID, models.TokenKindRunnerRegistration, r.Name, tokenHash, expires).Scan(&tokenID)
	if err != nil {
		return nil, fmt.Errorf("creating registration token: %w", err)
	}
	// A pending runner whose token lapsed unused gives its name back.
	_, err = tx.Exec(ctx, `
		UPDATE runners r SET revoked_at = now(), updated_at = now()
		WHERE r.tenant_id = $1 AND r.name = $2 AND r.revoked_at IS NULL AND r.public_key IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM api_tokens t
			WHERE t.tenant_id = $1 AND t.id = r.registration_token_id
			  AND t.revoked_at IS NULL AND t.expires_at > now())
	`, r.TenantID, r.Name)
	if err != nil {
		return nil, fmt.Errorf("retiring lapsed pending runner: %w", err)
	}
	var taken bool
	err = tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM runners WHERE tenant_id = $1 AND name = $2 AND revoked_at IS NULL)
	`, r.TenantID, r.Name).Scan(&taken)
	if err != nil {
		return nil, fmt.Errorf("checking runner name: %w", err)
	}
	if taken {
		return nil, errNameTaken
	}
	out, err := scanRunner(tx.QueryRow(ctx, `
		INSERT INTO runners AS r (tenant_id, name, labels, max_sessions, registration_token_id, created_by)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+runnerCols, r.TenantID, r.Name, r.Labels, r.MaxSessions, tokenID, userID))
	if err != nil {
		return nil, fmt.Errorf("creating runner: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing runner: %w", err)
	}
	out.TokenExpiresAt = &expires
	return out, nil
}

// errTokenRefused covers every reason a registration token is not
// accepted: unknown, expired, already used, or its runner revoked. The
// caller learns nothing about which.
var errTokenRefused = errors.New("registration token is invalid, expired or already used")

// redeemRegistration consumes a token and fills in its runner. The token
// is marked used by the same statement that finds it, so two redemptions
// racing each other cannot both succeed.
func redeemRegistration(ctx context.Context, pool *pgxpool.Pool, tokenHash string, pubKey []byte, hostname, version string) (*Runner, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("starting transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	// The hash is the lookup key, as in models.LookupAPIToken: the tenant
	// is what the row tells us, so it cannot be a filter here.
	var tokenID, tenantID uuid.UUID
	err = tx.QueryRow(ctx, `
		UPDATE api_tokens SET revoked_at = now(), last_used_at = now()
		WHERE token_hash = $1 AND kind = $2 AND revoked_at IS NULL AND expires_at > now()
		RETURNING id, tenant_id
	`, tokenHash, models.TokenKindRunnerRegistration).Scan(&tokenID, &tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errTokenRefused
	}
	if err != nil {
		return nil, fmt.Errorf("redeeming registration token: %w", err)
	}
	r, err := scanRunner(tx.QueryRow(ctx, `
		UPDATE runners AS r SET public_key = $3, hostname = $4, version = $5,
			registered_at = now(), updated_at = now()
		WHERE r.tenant_id = $1 AND r.registration_token_id = $2
		  AND r.public_key IS NULL AND r.revoked_at IS NULL
		RETURNING `+runnerCols, tenantID, tokenID, pubKey, hostname, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errTokenRefused
	}
	if err != nil {
		return nil, fmt.Errorf("registering runner: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing registration: %w", err)
	}
	return r, nil
}

// getRunner loads one runner of a tenant; nil if there is none.
func getRunner(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID) (*Runner, error) {
	r, err := scanRunner(pool.QueryRow(ctx, `
		SELECT `+runnerCols+` FROM runners r WHERE r.tenant_id = $1 AND r.id = $2
	`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // not found is not an error
	}
	if err != nil {
		return nil, fmt.Errorf("loading runner: %w", err)
	}
	return r, nil
}

// listRunners returns a tenant's runners, live ones first.
func listRunners(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) ([]*Runner, error) {
	rows, err := pool.Query(ctx, `
		SELECT `+runnerCols+`, t.expires_at
		FROM runners r
		LEFT JOIN api_tokens t ON t.id = r.registration_token_id AND t.tenant_id = r.tenant_id
			AND r.public_key IS NULL
		WHERE r.tenant_id = $1
		ORDER BY (r.revoked_at IS NOT NULL), r.name, r.created_at
	`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("listing runners: %w", err)
	}
	defer rows.Close()
	var out []*Runner
	for rows.Next() {
		var exp *time.Time
		r, err := scanRunner(rows, &exp)
		if err != nil {
			return nil, fmt.Errorf("scanning runner: %w", err)
		}
		r.TokenExpiresAt = exp
		out = append(out, r)
	}
	return out, rows.Err()
}

// revokeRunner marks one runner revoked and voids its unused registration
// token. It reports whether a live runner was found.
func revokeRunner(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID) (bool, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE runners SET revoked_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND revoked_at IS NULL
	`, tenantID, id)
	if err != nil {
		return false, fmt.Errorf("revoking runner: %w", err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE api_tokens SET revoked_at = now()
		WHERE tenant_id = $1 AND kind = $3 AND revoked_at IS NULL
		  AND id = (SELECT registration_token_id FROM runners WHERE tenant_id = $1 AND id = $2)
	`, tenantID, id, models.TokenKindRunnerRegistration)
	if err != nil {
		return false, fmt.Errorf("voiding registration token: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// revokeRegistrations voids every unused registration token of a tenant
// and retires the pending runners waiting on them: level one of
// revocation, no new runner can join. It returns how many were pending.
func revokeRegistrations(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (int64, error) {
	_, err := pool.Exec(ctx, `
		UPDATE api_tokens SET revoked_at = now()
		WHERE tenant_id = $1 AND kind = $2 AND revoked_at IS NULL
	`, tenantID, models.TokenKindRunnerRegistration)
	if err != nil {
		return 0, fmt.Errorf("voiding registration tokens: %w", err)
	}
	tag, err := pool.Exec(ctx, `
		UPDATE runners SET revoked_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND public_key IS NULL AND revoked_at IS NULL
	`, tenantID)
	if err != nil {
		return 0, fmt.Errorf("retiring pending runners: %w", err)
	}
	return tag.RowsAffected(), nil
}

// revokeAllRunners is level two: every runner of the tenant, registered or
// pending. It returns the ids that were live so their sockets can be cut.
func revokeAllRunners(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) ([]uuid.UUID, error) {
	if _, err := revokeRegistrations(ctx, pool, tenantID); err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, `
		UPDATE runners SET revoked_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND revoked_at IS NULL
		RETURNING id
	`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("revoking runners: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// noteRunnerHello records what a runner reported on connecting.
func noteRunnerHello(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID, hostname, version string) error {
	_, err := pool.Exec(ctx, `
		UPDATE runners SET hostname = $3, version = $4, last_seen_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND id = $2
	`, tenantID, id, hostname, version)
	if err != nil {
		return fmt.Errorf("recording runner hello: %w", err)
	}
	return nil
}

// touchRunner bumps last_seen_at, at most once a minute, and reports
// whether the runner has been revoked. One statement per heartbeat does
// both jobs.
func touchRunner(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID) (revoked bool, err error) {
	_, err = pool.Exec(ctx, `
		UPDATE runners SET last_seen_at = now()
		WHERE tenant_id = $1 AND id = $2
		  AND (last_seen_at IS NULL OR last_seen_at < now() - interval '1 minute')
	`, tenantID, id)
	if err != nil {
		return false, fmt.Errorf("touching runner: %w", err)
	}
	err = pool.QueryRow(ctx, `
		SELECT revoked_at IS NOT NULL FROM runners WHERE tenant_id = $1 AND id = $2
	`, tenantID, id).Scan(&revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil // deleted is as good as revoked
	}
	if err != nil {
		return false, fmt.Errorf("checking runner revocation: %w", err)
	}
	return revoked, nil
}
