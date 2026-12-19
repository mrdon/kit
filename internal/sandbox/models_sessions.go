package sandbox

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SessionRow is a sandbox_sessions row.
type SessionRow struct {
	ID           uuid.UUID
	TenantID     uuid.UUID
	RunID        *uuid.UUID
	RunnerID     uuid.UUID
	ImageVersion string
	ExpiresAt    time.Time
	Status       string
}

func insertSession(ctx context.Context, pool *pgxpool.Pool, s SessionRow) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO sandbox_sessions (id, tenant_id, run_id, runner_id, image_version, expires_at, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, s.ID, s.TenantID, s.RunID, s.RunnerID, s.ImageVersion, s.ExpiresAt, statusOpen)
	if err != nil {
		return fmt.Errorf("recording sandbox session: %w", err)
	}
	return nil
}

// getSession loads one session of a tenant; nil if there is none.
func getSession(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID) (*SessionRow, error) {
	rows, err := pool.Query(ctx, `
		SELECT id, tenant_id, run_id, runner_id, image_version, expires_at, status
		FROM sandbox_sessions WHERE tenant_id = $1 AND id = $2
	`, tenantID, id)
	if err != nil {
		return nil, fmt.Errorf("loading sandbox session: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	s := &SessionRow{}
	if err := rows.Scan(&s.ID, &s.TenantID, &s.RunID, &s.RunnerID, &s.ImageVersion, &s.ExpiresAt, &s.Status); err != nil {
		return nil, fmt.Errorf("scanning sandbox session: %w", err)
	}
	return s, nil
}

// endSession moves an open session to closed or lost.
func endSession(ctx context.Context, pool *pgxpool.Pool, tenantID, id uuid.UUID, status string) error {
	_, err := pool.Exec(ctx, `
		UPDATE sandbox_sessions SET status = $3, closed_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND status = 'open'
	`, tenantID, id, status)
	if err != nil {
		return fmt.Errorf("ending sandbox session: %w", err)
	}
	return nil
}

// loseRunnerSessions marks every open session on a runner lost: its
// socket dropped, and until R3 nothing resumes them.
func loseRunnerSessions(ctx context.Context, pool *pgxpool.Pool, tenantID, runnerID uuid.UUID) error {
	_, err := pool.Exec(ctx, `
		UPDATE sandbox_sessions SET status = 'lost', closed_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND runner_id = $2 AND status = 'open'
	`, tenantID, runnerID)
	if err != nil {
		return fmt.Errorf("marking sessions lost: %w", err)
	}
	return nil
}

// Retention for Prune.
const (
	runnerUnseenRetention = 30 * 24 * time.Hour
	pendingRetention      = 24 * time.Hour
	sessionRowRetention   = 30 * 24 * time.Hour
	// endedRunGrace keeps Prune off a session whose run is just starting
	// or just ending.
	endedRunGrace = 5 * time.Minute
)

// Prune is one tenant's housekeeping: sessions past their expiry are
// marked expired, sessions whose agent run is no longer running are closed, runners unseen for 30 days are deleted, as are pending
// runners whose token lapsed a day ago, and finished session rows older
// than 30 days.
func Prune(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) error {
	stmts := []struct {
		what, sql string
		arg       any
	}{
		{"expiring sessions", `
			UPDATE sandbox_sessions SET status = 'expired', closed_at = now(), updated_at = now()
			WHERE tenant_id = $1 AND status = 'open' AND expires_at < now() - $2::interval`, time.Minute},
		// A run that is not running holds no sandbox: it ended, or it is
		// parked on an approval card and will open a new one. A row still
		// open for it was left by a Kit process that died mid-run.
		{"closing sessions whose run ended", `
			UPDATE sandbox_sessions s SET status = 'closed', closed_at = now(), updated_at = now()
			WHERE s.tenant_id = $1 AND s.status = 'open' AND s.run_id IS NOT NULL
			  AND s.created_at < now() - $2::interval
			  AND NOT EXISTS (SELECT 1 FROM agent_runs r
			                  WHERE r.tenant_id = s.tenant_id AND r.id = s.run_id AND r.status = 'running')`, endedRunGrace},
		{"deleting old sessions", `
			DELETE FROM sandbox_sessions
			WHERE tenant_id = $1 AND status <> 'open' AND updated_at < now() - $2::interval`, sessionRowRetention},
		{"deleting unseen runners", `
			DELETE FROM runners
			WHERE tenant_id = $1 AND public_key IS NOT NULL
			  AND COALESCE(last_seen_at, registered_at, created_at) < now() - $2::interval`, runnerUnseenRetention},
		{"deleting stale pending runners", `
			DELETE FROM runners
			WHERE tenant_id = $1 AND public_key IS NULL AND created_at < now() - $2::interval`, pendingRetention},
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s.sql, tenantID, s.arg); err != nil {
			return fmt.Errorf("%s: %w", s.what, err)
		}
	}
	return nil
}
