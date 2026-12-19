package menu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// HappyHourState is the stored row: the setting, plus what the last Square
// sync left behind.
type HappyHourState struct {
	Config HappyHour

	// Configured is false for a workspace that has never saved a happy hour,
	// in which case Config is DefaultHappyHour and nothing is shown anywhere.
	Configured bool

	// SquareIDs are the standing catalog objects Kit keeps in Square for
	// happy hour. They are updated in place and never deleted; see
	// happy_hour_square.go.
	SquareIDs []string
	// SyncedHash is the Square state the last sync aimed for (squareKey),
	// recorded whether or not it got there, so a failing sync is retried on a
	// timer rather than every minute.
	SyncedHash string
	SyncedAt   *time.Time
	SyncLog    string
	SyncOK     bool
	UpdatedAt  time.Time
}

// OnAt reports whether happy hour is on at now.
func (s *HappyHourState) OnAt(now time.Time, loc *time.Location) bool {
	return s.Configured && s.Config.OnAt(now, loc)
}

// squareKey is the Square state wanted: "off" when there is no schedule to
// run, or "on:" plus the setting's hash. It does not depend on the time of
// day -- Square runs the schedule itself -- so it only changes when somebody
// changes the setting.
func (s *HappyHourState) squareKey() string {
	if !s.Config.Enabled || len(s.Config.Beers) == 0 {
		return "off"
	}
	return "on:" + s.Config.Hash()
}

// InSync reports whether Square holds what the setting says.
func (s *HappyHourState) InSync() bool {
	return s.SyncOK && s.SyncedHash == s.squareKey()
}

// LoadHappyHour reads the workspace's happy hour. A workspace with none gets
// the default setting, switched off, rather than an error.
func LoadHappyHour(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (*HappyHourState, error) {
	// The live column held Start now / End now, which no longer exist. It is
	// left in the table (migrations are additive) and not read.
	const q = `SELECT config, square_ids, synced_hash, synced_at, sync_log, sync_ok, updated_at
	           FROM app_menu_happy_hour WHERE tenant_id = $1`
	var (
		s           HappyHourState
		cfgRaw, ids []byte
	)
	err := pool.QueryRow(ctx, q, tenantID).Scan(&cfgRaw, &ids, &s.SyncedHash,
		&s.SyncedAt, &s.SyncLog, &s.SyncOK, &s.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return &HappyHourState{Config: DefaultHappyHour(), SquareIDs: []string{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading happy hour: %w", err)
	}
	s.Config = DefaultHappyHour()
	if err := json.Unmarshal(cfgRaw, &s.Config); err != nil {
		return nil, fmt.Errorf("decoding happy hour: %w", err)
	}
	if err := json.Unmarshal(ids, &s.SquareIDs); err != nil {
		return nil, fmt.Errorf("decoding happy hour square ids: %w", err)
	}
	s.Configured = true
	return &s, nil
}

// SaveHappyHour writes the setting. It does not touch Square: that is a sync,
// done on purpose and in front of somebody, never as a side effect of a save.
func SaveHappyHour(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, h HappyHour) error {
	raw, err := json.Marshal(h)
	if err != nil {
		return fmt.Errorf("encoding happy hour: %w", err)
	}
	const q = `INSERT INTO app_menu_happy_hour (tenant_id, config)
	           VALUES ($1, $2)
	           ON CONFLICT (tenant_id) DO UPDATE
	             SET config = EXCLUDED.config, updated_at = NOW()`
	if _, err := pool.Exec(ctx, q, tenantID, raw); err != nil {
		return fmt.Errorf("saving happy hour: %w", err)
	}
	return nil
}

// RecordHappyHourSync stores the outcome of a Square sync. ids is every
// standing object Kit keeps in Square for happy hour, so the next sync
// updates them rather than making more.
func RecordHappyHourSync(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID,
	ids []string, hash, log string, ok bool,
) error {
	if ids == nil {
		ids = []string{}
	}
	rawIDs, err := json.Marshal(ids)
	if err != nil {
		return fmt.Errorf("encoding square ids: %w", err)
	}
	const q = `UPDATE app_menu_happy_hour
	           SET square_ids = $2, synced_hash = $3, synced_at = NOW(),
	               sync_log = $4, sync_ok = $5
	           WHERE tenant_id = $1`
	if _, err := pool.Exec(ctx, q, tenantID, rawIDs, hash, log, ok); err != nil {
		return fmt.Errorf("recording happy hour sync: %w", err)
	}
	return nil
}
